package handlers

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// defaultStaleWindow is how far back the progress listing looks when the client
// names no time. Polling is a short-lived activity around an upload, so a window
// of minutes is what a client that has just lost its place wants back.
const defaultStaleWindow = 5 * time.Minute

// errNoCaller reports a request that reached a handler without an identified
// user. The JWT middleware is what sets the local, so this means the route is
// not behind it — a wiring failure that must refuse the request rather than
// invent an identity for it.
var errNoCaller = errors.New("no authenticated caller")

// errMalformedID and errMalformedTimestamp report input the handler could not
// read at all: a path parameter that is not a UUID, and a ?since that is not a
// timestamp.
var (
	errMalformedID        = errors.New("malformed id")
	errMalformedTimestamp = errors.New("malformed timestamp")
)

// EventHandler is the HTTP surface of the event service.
//
// It holds no rules of its own: it binds a request, calls the service, and turns
// the service's sentinel errors into responses. What a response may contain —
// formats, limits, and how much of an event a caller is shown — is decided in
// the service, and who may reach the route at all is decided in the route table.
// Nothing here repeats either, and a handler that grew a rule would be a second
// place for it to be wrong.
type EventHandler struct{ events *service.EventService }

func NewEventHandler(events *service.EventService) *EventHandler {
	return &EventHandler{events: events}
}

// createEventRequest is the body of POST /.
type createEventRequest struct {
	Name string `json:"name"`
}

// requestUploadsRequest is the body of POST /:eventID/uploads.
//
// Every photo carries its own size: a presigned PUT signs the content length
// into the URL, so the client has to declare what it is about to send, and the
// batch is one URL per declared photo.
type requestUploadsRequest struct {
	Photos []requestedUpload `json:"photos"`
}

type requestedUpload struct {
	SizeBytes int64 `json:"size_bytes"`
	// ThumbnailBytes is optional. The client downscales what it already decoded
	// for the upload, so a thumbnail is nearly free to produce and is what keeps
	// a grid view from downloading full-size photos — but it is not required,
	// and a client that omits it gets URLs for the original alone.
	ThumbnailBytes int64 `json:"thumbnail_size_bytes,omitempty"`
	// SHA256 is the base64 SHA-256 of the original, which is how the service
	// recognises a photo the event already holds.
	SHA256 string `json:"sha256"`
}

// requestCoverRequest is the body of POST /:eventID/cover. The size and the hash are
// declared because both are signed into the presigned PUT.
type requestCoverRequest struct {
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// completeCoverRequest is the body of POST /:eventID/cover/complete.
type completeCoverRequest struct {
	UploadID string `json:"upload_id"`
}

// eventListResponse is the body of GET /.
type eventListResponse struct {
	Events []models.Event `json:"events"`
	// Total is how many events this caller may see. Not how many this page
	// carries — so a client can tell whether another page exists without
	// over-fetching one — and deliberately not the size of the catalogue either,
	// because for an ordinary user that number counts events they cannot open.
	// It is the total of the same listing the page came from, narrowed by the
	// same rule: the catalogue for an administrator, the events they appear in
	// for anyone else.
	Total int64 `json:"total"`
}

// photoListResponse is the body of GET /:eventID/photos.
type photoListResponse struct {
	Photos []service.PhotoView `json:"photos"`
	Total  int64               `json:"total"`
}

// changedPhotosResponse is the body of GET /:eventID/photos/stale. It carries no
// total: the query answers "what changed since", and a count of everything that
// ever changed is not a fact the poller can use.
type changedPhotosResponse struct {
	Photos []service.PhotoView `json:"photos"`
	// NextAfter and NextSince are the cursor for the following poll: the last row
	// of a page that had one, and the caller's own cursor back when nothing
	// changed. Both are needed, because they are compared as a row — sending back
	// the id against an unchanged `since` would re-serve every row whose
	// timestamp is later than it.
	//
	// No omitempty on NextAfter: a uuid.UUID is a [16]byte array, which no
	// encoder reads as empty, so the tag would only suggest an absence that
	// cannot happen.
	NextAfter uuid.UUID `json:"next_after"`
	NextSince time.Time `json:"next_since"`
}

// Create handles POST / — an administrator creates an event and becomes its
// owner.
//
// This reaches for the caller's id to record it as the owner, not to decide
// anything: the route carries RequireAdmin, so anybody who gets this far is an
// administrator already, and the handler holds no rule of its own about that.
func (h *EventHandler) Create(c fiber.Ctx) error {
	caller, err := callerID(c)
	if err != nil {
		return mapServiceError(c, err)
	}

	var request createEventRequest
	if err := c.Bind().JSON(&request); err != nil {
		return utils.ValidationError(c, "request body must be a JSON object with a name")
	}

	event, err := h.events.Create(c.Context(), caller, request.Name)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusCreated, event)
}

// List handles GET / — events newest first, one page at a time, narrowed to the
// ones this caller may see and, with q, to those whose name contains it.
func (h *EventHandler) List(c fiber.Ctx) error {
	caller, err := callerFrom(c)
	if err != nil {
		return mapServiceError(c, err)
	}

	page, err := service.ParsePage(c.Query("limit"), c.Query("offset"))
	if err != nil {
		return mapServiceError(c, err)
	}

	events, total, err := h.events.List(c.Context(), caller, c.Query("q"), page)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, eventListResponse{Events: events, Total: total})
}

// Get handles GET /:eventID — an event this caller may see.
func (h *EventHandler) Get(c fiber.Ctx) error {
	caller, err := callerFrom(c)
	if err != nil {
		return mapServiceError(c, err)
	}

	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	event, err := h.events.Get(c.Context(), eventID, caller)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, event)
}

// Limits handles GET /limits — the upload limits the admin page checks against.
func (h *EventHandler) Limits(c fiber.Ctx) error {
	return utils.SuccessResponse(c, fiber.StatusOK, h.events.Limits())
}

// Delete handles DELETE /:eventID — an administrator removes the event and its
// objects.
//
// No caller is read: the route carries RequireAdmin, and the service holds no
// rule about who may delete. The id is the only thing this needs.
func (h *EventHandler) Delete(c fiber.Ctx) error {
	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	if err := h.events.DeleteEvent(c.Context(), eventID); err != nil {
		return mapServiceError(c, err)
	}

	return c.SendStatus(fiber.StatusNoContent)
}

// RequestUploads handles POST /:eventID/uploads — one presigned upload per photo
// the caller is about to send to any event.
//
// Administrator, by the route's RequireAdmin. No caller is read.
func (h *EventHandler) RequestUploads(c fiber.Ctx) error {
	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	var request requestUploadsRequest
	if err := c.Bind().JSON(&request); err != nil {
		return utils.ValidationError(c, "request body must be a JSON object with a photos array")
	}

	sizes := make([]service.UploadRequest, 0, len(request.Photos))
	for _, photo := range request.Photos {
		sizes = append(sizes, service.UploadRequest{
			SizeBytes:      photo.SizeBytes,
			ThumbnailBytes: photo.ThumbnailBytes,
			SHA256:         photo.SHA256,
		})
	}

	batch, err := h.events.RequestUploads(c.Context(), eventID, sizes)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusCreated, batch)
}

// CompleteUpload handles POST /:eventID/photos/:photoID/complete — an
// administrator confirms an object landed, and that it passes the format gate.
func (h *EventHandler) CompleteUpload(c fiber.Ctx) error {
	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	photoID, err := pathID(c, "photoID")
	if err != nil {
		return mapServiceError(c, err)
	}

	photo, err := h.events.CompleteUpload(c.Context(), eventID, photoID)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, photo)
}

// RequestCover handles POST /:eventID/cover — a presigned upload for a new cover
// image. Administrator, by the route's RequireAdmin.
func (h *EventHandler) RequestCover(c fiber.Ctx) error {
	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	var request requestCoverRequest
	if err := c.Bind().JSON(&request); err != nil {
		return mapServiceError(c, service.ErrInvalidCover)
	}

	cover, err := h.events.RequestCover(c.Context(), eventID, request.SizeBytes, request.SHA256)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, cover)
}

// CompleteCover handles POST /:eventID/cover/complete — an administrator confirms
// one upload landed and passes the format gate.
func (h *EventHandler) CompleteCover(c fiber.Ctx) error {
	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	var request completeCoverRequest
	if err := c.Bind().JSON(&request); err != nil {
		return invalidUploadID(c)
	}
	uploadID, err := uuid.Parse(request.UploadID)
	if err != nil || uploadID == uuid.Nil {
		return invalidUploadID(c)
	}

	event, err := h.events.CompleteCover(c.Context(), eventID, uploadID)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, event)
}

// invalidUploadID refuses a /cover/complete body, whose only field is upload_id.
func invalidUploadID(c fiber.Ctx) error {
	return utils.ErrorResponse(c, fiber.StatusBadRequest, "invalid_cover", "upload_id must be a uuid")
}

// ListPhotos handles GET /:eventID/photos — the photos of an event this caller
// may see.
func (h *EventHandler) ListPhotos(c fiber.Ctx) error {
	caller, err := callerFrom(c)
	if err != nil {
		return mapServiceError(c, err)
	}

	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	page, err := service.ParsePage(c.Query("limit"), c.Query("offset"))
	if err != nil {
		return mapServiceError(c, err)
	}

	// Only an explicit "true" asks for the caller's own photos. It is a narrowing
	// the client requests, not one it can decline: for an ordinary user the
	// service scopes the listing to their own photos whatever this says, because
	// the alternative to that scope is every photo anybody uploaded.
	mine := c.Query("mine") == "true"

	photos, total, err := h.events.ListPhotos(c.Context(), eventID, caller, mine, page)
	if err != nil {
		return mapServiceError(c, err)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, photoListResponse{Photos: photos, Total: total})
}

// StalePhotos handles GET /:eventID/photos/stale — the photos of an event whose
// row changed after ?since, which is what a client polls while uploading.
//
// An administrator's route despite being a read, because the activity it reports
// on is: only an administrator uploads, so only an administrator has progress to
// poll for. No caller is read.
func (h *EventHandler) StalePhotos(c fiber.Ctx) error {
	eventID, err := pathID(c, "eventID")
	if err != nil {
		return mapServiceError(c, err)
	}

	since, err := sinceQuery(c)
	if err != nil {
		return mapServiceError(c, err)
	}

	// The cursor's second half. It is what makes the stream pageable at all: a
	// batch of photos is inserted in one statement and every row of it carries
	// the same timestamp, so a time alone cannot distinguish the rows one page
	// ended on from the ones the next should start at.
	after, err := afterQuery(c)
	if err != nil {
		return mapServiceError(c, err)
	}

	// No offset: this listing is a "what changed" stream ordered by the change
	// itself, and the service does not accept one for it.
	page, err := service.ParsePage(c.Query("limit"), "")
	if err != nil {
		return mapServiceError(c, err)
	}

	photos, err := h.events.StalePhotos(c.Context(), eventID, since, after, page)
	if err != nil {
		return mapServiceError(c, err)
	}

	// Both halves of the cursor, from the last row of this page. Sending back
	// only the id would leave the client re-sending its original `since`, and
	// `(updated_at, id) > (since, lastID)` is decided by the *first* element — so
	// every row with a later timestamp would be served again on every poll and
	// the stream would never advance past its first page.
	//
	// An empty page answers with the cursor it was asked about, so "nothing
	// changed" leaves the poller exactly where it was. The zero value would not:
	// it reaches the client as the nil uuid and the beginning of time, and the
	// next poll is then served the event's whole history from its first row.
	response := changedPhotosResponse{
		Photos:    photos,
		NextAfter: after,
		NextSince: since,
	}
	if last := len(photos) - 1; last >= 0 {
		response.NextAfter = photos[last].ID
		response.NextSince = photos[last].UpdatedAt
	}

	return utils.SuccessResponse(c, fiber.StatusOK, response)
}

// afterQuery reads the ?after parameter, the id half of the progress cursor.
//
// An absent one is the first poll, which the repository reads as "everything at
// or after ?since". A malformed one is refused rather than ignored: falling back
// to the first page would re-serve the whole window and leave a client that is
// paging through a batch looking at the same rows forever.
func afterQuery(c fiber.Ctx) (uuid.UUID, error) {
	value := c.Query("after")
	if value == "" {
		return uuid.Nil, nil
	}

	id, err := uuid.Parse(value)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: after: %v", errMalformedID, err)
	}
	return id, nil
}

// callerFrom reads everything the reads are scoped by: the user the JWT
// middleware identified, and the role it decided.
//
// The two are read together because a read needs both and neither alone is
// enough — the id says whose photos to look for, the role says whether to look
// for anyone's. callerID stays underneath it for the routes that want only the
// id, and keeps its contract: a missing or unparseable id is an error rather
// than a zero UUID, so a caller cannot be invented by omission.
//
// is_admin is read as a plain bool with the failure ignored, and that is the
// fail-closed choice. Every request behind the verifier carries the local, so
// the ignored failure is unreachable in practice — and if it ever were reached,
// the answer is "ordinary user", which scopes a read to the caller's own photos.
// RequireAdmin is what turns a missing role into a refusal, on the routes that
// need one; a read route is not behind it, and treating the absence as an error
// here would fail every read an ordinary user makes.
func callerFrom(c fiber.Ctx) (service.Caller, error) {
	id, err := callerID(c)
	if err != nil {
		return service.Caller{}, err
	}

	admin, _ := c.Locals("is_admin").(bool)
	return service.Caller{ID: id, Admin: admin}, nil
}

// callerID reads the user the JWT middleware identified.
//
// A missing or unparseable id is an error, never a zero UUID: a zero owner id
// would create an event nobody owns, which nobody — including the admin who
// asked for it — could then add to or delete.
//
// It decides nothing on its own. Which routes are reachable by whom is settled
// in the route table, and the reads are scoped by callerFrom above; a handler
// reaching for this expecting a rule would find none. That is also why the
// writes that no longer need a caller do not call it — Delete, the upload
// requests and the confirmation take only the ids they act on.
func callerID(c fiber.Ctx) (uuid.UUID, error) {
	value, ok := c.Locals("user_id").(string)
	if !ok || value == "" {
		return uuid.Nil, errNoCaller
	}

	id, err := uuid.Parse(value)
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: user_id: %v", errNoCaller, err)
	}

	return id, nil
}

// pathID parses a UUID path parameter. A malformed id is a client error rather
// than a not-found: the resource the caller named could never have existed, and
// answering 404 would suggest it did until the id was typed differently.
func pathID(c fiber.Ctx, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(c.Params(name))
	if err != nil {
		return uuid.Nil, fmt.Errorf("%w: %s", errMalformedID, name)
	}
	return id, nil
}

// sinceQuery reads the ?since parameter, defaulting to a recent window so a
// client that omits it gets the changes it is most likely asking about instead
// of the whole event's history.
func sinceQuery(c fiber.Ctx) (time.Time, error) {
	value := c.Query("since")
	if value == "" {
		return time.Now().Add(-defaultStaleWindow), nil
	}

	since, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: since: %v", errMalformedTimestamp, err)
	}
	return since, nil
}

// mapServiceError turns an error into the response the client sees.
//
// It is the only place a status is chosen, so two routes cannot answer the same
// failure differently, and the only place an error string is considered: every
// branch here either returns a message written for the client or falls through
// to a 500 that carries none of the real error. The real error goes to the log,
// which is the only place it is safe — it names object keys, SQL and other
// people's ids.
func mapServiceError(c fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, errNoCaller):
		return utils.UnauthorizedError(c, "authentication is required")

	case errors.Is(err, errMalformedID), errors.Is(err, errMalformedTimestamp):
		return utils.ValidationError(c, "event and photo ids must be uuids and since must be an RFC3339 timestamp")

	case errors.Is(err, service.ErrInvalidName):
		return utils.ValidationError(c, "name must be a non-empty string of at most 200 bytes and must not contain '/'")

	case errors.Is(err, service.ErrInvalidQuery):
		return utils.ValidationError(c, "q must be at most 200 bytes")

	case errors.Is(err, service.ErrInvalidPage):
		return utils.ValidationError(c, "limit and offset must be non-negative integers")

	case errors.Is(err, service.ErrInvalidBatch):
		return utils.ValidationError(c, "photos must carry a size_bytes between 1 and the maximum upload size and a distinct base64 sha256 of 32 bytes, and the batch must not be empty or larger than the maximum batch")

	case errors.Is(err, service.ErrInvalidCover):
		return utils.ErrorResponse(c, fiber.StatusBadRequest, "invalid_cover", "size_bytes must be between 1 and the maximum upload size and sha256 the base64 of 32 bytes")

	// The row is in a state that refuses the move — a photo whose upload was
	// rejected, say, or one deleted while the request was in flight. A retried
	// confirmation is not this case: the service answers that one with the row it
	// already has, because the state it reached is the one the caller wanted.
	case errors.Is(err, interfaces.ErrIllegalTransition):
		return utils.ConflictError(c, "illegal_transition", "the photo is not in a state that allows this")

	case errors.Is(err, service.ErrUploadConflict):
		return utils.ConflictError(c, "upload_conflict", "another upload of the same content was stored first; request the upload again")

	case errors.Is(err, service.ErrEventExists):
		return utils.ConflictError(c, "event_exists", "an event with that name already exists")

	// One answer for both halves of the same fact: there is no event here for
	// you. The service reports an event that does not exist and one the caller
	// may not see with the same sentinel, so a client cannot tell them apart —
	// and the reason it must not is that confirming "that event exists, you just
	// cannot look at it" is itself a fact about somebody else's work.
	case errors.Is(err, service.ErrEventNotFound):
		return utils.NotFoundError(c, "event_not_found")

	// One value, not two: the service re-exports the repository's sentinel, so
	// this also answers the not-found a guarded UPDATE raises when it matches no
	// row because the photo was deleted while the request was in flight.
	case errors.Is(err, service.ErrPhotoNotFound):
		return utils.NotFoundError(c, "photo_not_found")

	case errors.Is(err, service.ErrUploadRejected):
		rejection, ok := errors.AsType[*service.UploadRejection](err)
		if ok {
			return utils.ErrorResponse(
				c,
				fiber.StatusUnprocessableEntity,
				"upload_rejected",
				rejection.Reason,
			)
		}
		return utils.ErrorResponse(
			c,
			fiber.StatusUnprocessableEntity,
			"upload_rejected",
			"",
		)

	default:
		log.Printf("event handler: %v", err)
		return utils.InternalError(c, "internal server error")
	}
}
