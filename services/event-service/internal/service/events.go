package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/imagefmt"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// maxNameBytes is the width of the name column. A longer name is refused
	// here rather than by the database, so the client gets a validation error
	// instead of a driver error.
	maxNameBytes = 200

	// objectKeyPrefix and defaultObjectExtension are the two halves of the
	// photo object key convention: events/<event_id>/<photo_id>.<ext>.
	objectKeyPrefix = "events"
	// defaultObjectExtension is what a key carries until the client says what it
	// uploaded. The extension is a hint for a human reading the bucket: the
	// format that counts is the one sniffed from the stored bytes, and that is
	// what CompleteUpload decides on.
	defaultObjectExtension = "jpg"

	// fallback* are guards, not policy. A zero here would not fail loudly, it
	// would remove a bound: an unbounded listing, a batch of no size, a format
	// check that reads nothing. Configuration validation is where the real
	// values are enforced; these exist so a caller that skips it cannot turn a
	// missing setting into an unbounded query.
	fallbackMaxBatchSize   = 100
	fallbackPageSize       = 50
	fallbackMaxPageSize    = 200
	fallbackSignatureBytes = 12

	// uploadReasons are the machine-readable failure codes recorded on a photo
	// the upload gate refused.
	reasonTooLarge          = "too_large"
	reasonUnsupportedFormat = "unsupported_format"
	// reasonNotUploaded is the object the client confirmed is not in storage.
	reasonNotUploaded = "not_uploaded"
	// reasonObjectMissing is a photo whose object has gone since it was
	// confirmed, found by the reconciler rather than by a request.
	reasonObjectMissing = "object_missing"
)

// The service's sentinel errors are its contract with the handlers: each one is
// a fact the HTTP layer knows how to answer. Anything not derived from one of
// these is an internal failure, and its text must never reach a client.
var (
	// ErrEventNotFound reports that no event has the requested id.
	ErrEventNotFound = errors.New("event not found")
	// ErrPhotoNotFound reports that no photo with that id belongs to the event.
	ErrPhotoNotFound = errors.New("photo not found")
	// ErrNotOwner reports that the caller does not own the event. It exists as
	// its own error so the handler can answer it as a 404 rather than a 403:
	// confirming that an event exists but belongs to someone else is itself a
	// disclosure, and the caller learns nothing by being told "not found".
	ErrNotOwner = errors.New("caller does not own this event")
	// ErrEventExists reports that the name is taken.
	ErrEventExists = errors.New("an event with that name already exists")
	// ErrInvalidName reports a name that cannot be stored.
	ErrInvalidName = errors.New("invalid event name")
	// ErrInvalidPage reports a limit or offset that is not a non-negative
	// integer.
	ErrInvalidPage = errors.New("invalid page")
	// ErrInvalidBatch reports a batch a client cannot be given URLs for: no
	// photos, more than the maximum, or a declared size that could never be
	// accepted.
	ErrInvalidBatch = errors.New("invalid upload batch")
	// ErrUploadRejected reports an object that failed the upload gate: too
	// large, or not an accepted image format.
	ErrUploadRejected = errors.New("upload rejected")
)

// UploadRejection carries the machine-readable reason an upload was refused.
//
// It unwraps to ErrUploadRejected, so a caller can ask either question — whether
// the upload was rejected, and why — without parsing a sentence.
type UploadRejection struct{ Reason string }

func (e *UploadRejection) Error() string { return "upload rejected: " + e.Reason }

func (e *UploadRejection) Unwrap() error { return ErrUploadRejected }

// Page is a requested slice of a listing.
//
// Limit and Offset arrive from the request and are clamped before any query is
// built: a repository that is handed a zero limit would happily return the whole
// table, so "no limit" is not a state this type can reach the database in.
type Page struct {
	Limit  int
	Offset int
}

// Normalize clamps a requested page into one the repository may be asked for.
//
// A limit of zero or less means "unspecified" and becomes the default; anything
// above the maximum becomes the maximum. The offset is simply floored at zero,
// since a negative one names no row.
func (p Page) Normalize(defaultSize, maxSize int) Page {
	switch {
	case p.Limit <= 0:
		p.Limit = defaultSize
	case p.Limit > maxSize:
		p.Limit = maxSize
	}
	if p.Offset < 0 {
		p.Offset = 0
	}
	return p
}

// ParsePage reads the limit and offset query parameters.
//
// A malformed value is refused rather than ignored: serving the first page
// because "limit" arrived as "abc" hides a client bug behind a response that
// looks fine. An absent value is not malformed — it means the default page.
func ParsePage(limit, offset string) (Page, error) {
	page := Page{}

	var err error
	if page.Limit, err = parsePageNumber(limit); err != nil {
		return Page{}, err
	}
	if page.Offset, err = parsePageNumber(offset); err != nil {
		return Page{}, err
	}

	return page, nil
}

func parsePageNumber(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	number, err := strconv.Atoi(value)
	if err != nil || number < 0 {
		return 0, fmt.Errorf("%w: %q", ErrInvalidPage, value)
	}
	return number, nil
}

// ServiceSettings is the service's slice of the configuration.
//
// It is a struct rather than the config type itself so this package does not
// depend on how configuration is loaded, and so a test can describe one.
type ServiceSettings struct {
	// Bucket is where a photo's object goes. It is stored on the row rather than
	// read from configuration at read time, so the reference survives a
	// configuration change.
	Bucket string
	// MaxUploadBytes bounds a single object. It is enforced three times, because
	// no single check can see both the request and the object: a declared size
	// above it is refused before a URL is signed, and the stored object's real
	// size is checked again when the upload is completed.
	MaxUploadBytes int64
	// UploadURLTTL is how long a download URL this service hands out stays
	// valid.
	UploadURLTTL time.Duration
	// MaxBatchSize bounds one batch of presigned uploads.
	MaxBatchSize int
	// DefaultPageSize is the page used when a request names no limit.
	DefaultPageSize int
	// MaxPageSize is the largest page a request may ask for.
	MaxPageSize int
	// SignatureBytes is how many leading bytes the format check reads.
	SignatureBytes int
}

// withDefaults fills in the settings a zero value would turn into a missing
// bound. See the fallback* constants.
func (s ServiceSettings) withDefaults() ServiceSettings {
	if s.DefaultPageSize <= 0 {
		s.DefaultPageSize = fallbackPageSize
	}
	if s.MaxPageSize < s.DefaultPageSize {
		s.MaxPageSize = max(fallbackMaxPageSize, s.DefaultPageSize)
	}
	if s.MaxBatchSize <= 0 {
		s.MaxBatchSize = fallbackMaxBatchSize
	}
	if s.SignatureBytes <= 0 {
		s.SignatureBytes = fallbackSignatureBytes
	}
	return s
}

// EventService holds the event-service business rules: who may change an event,
// how an upload is confirmed, and what a listing may contain.
//
// Every dependency is one of the interfaces package's contracts, never a
// concrete store, so the rules can be exercised without a database or an object
// store. Authorization lives here rather than in the handlers: the rule "only
// the owner may change an event" is a fact about the product, and a handler that
// forgot it would be a second place the rule could be wrong.
type EventService struct {
	events   interfaces.EventRepository
	photos   interfaces.PhotoRepository
	faces    interfaces.PhotoFaceRepository
	results  interfaces.ProcessedResultRepository
	blobs    interfaces.Blobs
	jobs     interfaces.JobPublisher
	settings ServiceSettings
}

func NewEventService(
	events interfaces.EventRepository,
	photos interfaces.PhotoRepository,
	faces interfaces.PhotoFaceRepository,
	results interfaces.ProcessedResultRepository,
	blobs interfaces.Blobs,
	jobs interfaces.JobPublisher,
	settings ServiceSettings,
) *EventService {
	return &EventService{
		events:   events,
		photos:   photos,
		faces:    faces,
		results:  results,
		blobs:    blobs,
		jobs:     jobs,
		settings: settings.withDefaults(),
	}
}

// Create adds an event, owned by ownerID.
//
// Uniqueness is left to the database. A read-then-write check here would race:
// two admins creating "Convocation 2026" at the same instant would both find the
// name free, and the second insert would fail anyway — the difference is that
// this version tells the caller what happened.
func (s *EventService) Create(ctx context.Context, ownerID uuid.UUID, name string) (*models.Event, error) {
	trimmed, err := validateName(name)
	if err != nil {
		return nil, err
	}

	event := &models.Event{ID: uuid.New(), OwnerID: ownerID, Name: trimmed}
	if err := s.events.Create(ctx, event); err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return nil, ErrEventExists
		}
		return nil, err
	}

	return event, nil
}

// List returns one page of events, newest first, with the total so a client can
// tell whether another page exists.
func (s *EventService) List(ctx context.Context, page Page) ([]models.Event, int64, error) {
	page = page.Normalize(s.settings.DefaultPageSize, s.settings.MaxPageSize)

	events, err := s.events.List(ctx, page.Limit, page.Offset)
	if err != nil {
		return nil, 0, err
	}

	total, err := s.events.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	return events, total, nil
}

// Get returns one event. Any authenticated caller may read it.
func (s *EventService) Get(ctx context.Context, id uuid.UUID) (*models.Event, error) {
	event, err := s.events.FindByID(ctx, id)
	if err != nil {
		return nil, translateNotFound(err, interfaces.ErrEventNotFound, ErrEventNotFound)
	}
	return event, nil
}

// UploadBatch is one batch of presigned uploads.
//
// The batch id is not stored: it labels the response so a client can match a
// completion to the batch that asked for it, and the photo ids inside it are
// what the rest of the API addresses.
type UploadBatch struct {
	BatchID uuid.UUID      `json:"batch_id"`
	EventID uuid.UUID      `json:"event_id"`
	Uploads []UploadTarget `json:"uploads"`
}

// UploadTarget is one photo a batch expects, and where to put it.
type UploadTarget struct {
	PhotoID   uuid.UUID                   `json:"photo_id"`
	ObjectKey string                      `json:"object_key"`
	Upload    *interfaces.PresignedUpload `json:"upload"`
}

// RequestUploads creates one pending photo per declared size and returns a
// presigned upload for each, so the browser can send the bytes straight to
// storage.
//
// Owner-only: adding to an event is the owner's privilege, and the check happens
// before anything is written.
//
// The sizes arrive from the client because a presigned PUT signs the content
// length into the URL — there is no policy document to carry a range, so the
// only pre-upload size check is the one the client declares. That declaration is
// therefore checked here and checked again against the stored object by
// CompleteUpload, which is what sees what actually landed.
func (s *EventService) RequestUploads(ctx context.Context, eventID, callerID uuid.UUID, sizes []int64) (*UploadBatch, error) {
	owns, err := s.events.OwnsEvent(ctx, eventID, callerID)
	if err != nil {
		return nil, err
	}
	if !owns {
		return nil, ErrNotOwner
	}

	// An empty batch and an oversized one are refused rather than trimmed: the
	// client asked for URLs by the dozen and would otherwise receive fewer than
	// it is waiting for, with nothing to say which photos were left out. A size
	// of zero or less is not uploadable at all, and one above the cap would be
	// signed into a URL the storage service then refuses — a failure the client
	// would discover only after sending the bytes.
	if len(sizes) < 1 || len(sizes) > s.settings.MaxBatchSize {
		return nil, ErrInvalidBatch
	}
	for _, size := range sizes {
		if size <= 0 || size > s.settings.MaxUploadBytes {
			return nil, ErrInvalidBatch
		}
	}

	photos := make([]models.Photo, 0, len(sizes))
	for range sizes {
		photoID := uuid.New()
		photos = append(photos, models.Photo{
			ID:      photoID,
			EventID: eventID,
			Bucket:  s.settings.Bucket,
			// The key is built from ids, never from anything the client sent:
			// a caller-supplied name is what lets one upload overwrite another.
			ObjectKey: photoObjectKey(eventID, photoID, defaultObjectExtension),
			// Set now rather than when the job is published. A result is
			// correlated by this key, and a fast peer can answer before the
			// publish that would have written it returns — the result would find
			// no row, be refused as permanently unappliable, and be deleted.
			JobKey: contract.JobKey(eventID, photoID),
			Status: models.PhotoStatusPending,
		})
	}

	// One statement for the whole batch. A half-created batch would hand out
	// URLs for rows that do not exist, and no upload could ever confirm them.
	if err := s.photos.CreateBatch(ctx, photos); err != nil {
		return nil, err
	}

	batch := &UploadBatch{
		BatchID: uuid.New(),
		EventID: eventID,
		Uploads: make([]UploadTarget, 0, len(photos)),
	}
	for i, photo := range photos {
		// The presign is deliberately after the insert: a URL is only useful
		// for a row that exists. A failure here leaves the rows pending, which
		// is the state the reconciler already sweeps.
		upload, err := s.blobs.PresignUpload(ctx, photo.ObjectKey, sizes[i])
		if err != nil {
			return nil, err
		}
		batch.Uploads = append(batch.Uploads, UploadTarget{
			PhotoID:   photo.ID,
			ObjectKey: photo.ObjectKey,
			Upload:    upload,
		})
	}

	return batch, nil
}

// CompleteUpload confirms that an uploaded object exists and is an image, which
// is what moves a photo out of pending.
//
// Owner-only, and the ownership check comes before the photo is even read: a
// caller who does not own the event must not be able to tell a photo of it from
// a photo id that was never used.
//
// declaredExtension is what the client says it uploaded. It is recorded by
// nothing and trusted by nothing — the extension is already part of the object
// key, and the format that matters is decided by sniffing the stored bytes. It
// is accepted so the route can carry what the client knows without the service
// pretending to believe it.
func (s *EventService) CompleteUpload(ctx context.Context, eventID, photoID, callerID uuid.UUID, declaredExtension string) (*models.Photo, error) {
	_ = declaredExtension

	owns, err := s.events.OwnsEvent(ctx, eventID, callerID)
	if err != nil {
		return nil, err
	}
	if !owns {
		return nil, ErrNotOwner
	}

	photo, err := s.photos.FindByID(ctx, photoID)
	if err != nil {
		return nil, translateNotFound(err, interfaces.ErrPhotoNotFound, ErrPhotoNotFound)
	}
	if photo.EventID != eventID {
		// A real photo of another event is answered exactly as a photo that does
		// not exist: saying which of the two it is would confirm the existence
		// of an object this caller has no claim on.
		return nil, ErrPhotoNotFound
	}

	// The size check that sees what actually landed. The presign signed the
	// length the client declared; this is the object that exists, so a client
	// that lied about it is caught here rather than downstream.
	size, err := s.blobs.Stat(ctx, photo.ObjectKey)
	if err != nil {
		if errors.Is(err, interfaces.ErrObjectNotFound) {
			// The client confirmed an upload that never landed — it raced its
			// own PUT, or the PUT failed and it did not notice. This is the
			// client's to correct, and it is correctable: the photo stays
			// pending, so the same presigned URL can be retried and confirmed
			// again. Answering 500 would say the server broke.
			return nil, &UploadRejection{Reason: reasonNotUploaded}
		}
		return nil, fmt.Errorf("stat object %q: %w", photo.ObjectKey, err)
	}
	if size > s.settings.MaxUploadBytes {
		return nil, s.rejectUpload(ctx, photo, reasonTooLarge)
	}

	// A ranged read of the head, not a download: the gate is here to refuse a
	// non-image before a job is queued, and the peer is the authority on whether
	// the bytes decode.
	prefix, err := s.blobs.ReadPrefix(ctx, photo.ObjectKey, s.settings.SignatureBytes)
	if err != nil {
		return nil, fmt.Errorf("read object prefix %q: %w", photo.ObjectKey, err)
	}
	if _, err := imagefmt.Sniff(prefix); err != nil {
		return nil, s.rejectUpload(ctx, photo, reasonUnsupportedFormat)
	}

	if err := s.photos.MarkUploaded(ctx, photo.ID); err != nil {
		return nil, err
	}
	// The row is the authority, but the repository only moves the stored status;
	// the caller gets the photo as it now is, not as it was read.
	photo.Status = models.PhotoStatusUploaded

	// The job is published only now: the object exists and the row is committed,
	// so a message on the queue always names something that can be fetched.
	job := contract.Job{
		SchemaVersion: contract.SchemaVersion,
		JobKey:        contract.JobKey(photo.EventID, photo.ID),
		EventID:       photo.EventID,
		PhotoID:       photo.ID,
		Bucket:        photo.Bucket,
		ObjectKey:     photo.ObjectKey,
		EnqueuedAt:    time.Now().Unix(),
	}
	if err := s.jobs.PublishJob(ctx, job); err != nil {
		// A publish failure is not the client's problem and not a reason to fail
		// the confirmation: the bytes are stored and the row is committed, and
		// asking for a re-upload would send them again for nothing. The photo
		// stays `uploaded`, which is exactly the state the reconciler sweeps —
		// so the work is delayed, not lost, and the response says uploaded
		// rather than claiming it is queued.
		log.Printf("complete upload: publish job for photo %s: %v", photo.ID, err)
		return photo, nil
	}

	if err := s.photos.MarkQueued(ctx, photo.ID); err != nil {
		if errors.Is(err, interfaces.ErrIllegalTransition) {
			// A result overtook the confirmation — the photo has already moved
			// past `queued`, which is the race this ordering exists to survive.
			// There is nothing left to record, and failing the request would
			// report an error for work that was done correctly.
			if current, readErr := s.photos.FindByID(ctx, photo.ID); readErr == nil {
				return current, nil
			}
		}
		return nil, err
	}
	photo.Status = models.PhotoStatusQueued

	return photo, nil
}

// rejectUpload removes an object that failed the gate and records why.
//
// The delete is what keeps a rejected upload from leaving an orphan: the row
// still points at its key, so bytes nothing will ever process would otherwise
// stay in the bucket, invisible to the API and paid for forever.
func (s *EventService) rejectUpload(ctx context.Context, photo *models.Photo, reason string) error {
	if err := s.blobs.Delete(ctx, photo.ObjectKey); err != nil {
		// Best effort. The upload is refused either way, and failing the request
		// here would leave the object behind anyway — it only turns a clear
		// rejection into a 500 the client can do nothing with.
		log.Printf("complete upload: delete rejected object %q: %v", photo.ObjectKey, err)
	}
	if err := s.photos.MarkFailed(ctx, photo.ID, reason); err != nil {
		// The client is told the truth — the upload was refused — even when the
		// row cannot be marked. The alternative, a 500, would hide a rejection
		// the bytes actually earned, and the reconciler sweeps the row regardless.
		log.Printf("complete upload: mark photo %s failed: %v", photo.ID, err)
	}

	return &UploadRejection{Reason: reason}
}

// PhotoView is one photo as the API reports it.
//
// The URLs are short-lived and signed here rather than stored: the bucket is
// private, and a URL that outlives the request is a credential that leaks into
// browser history, chat logs and screenshots.
type PhotoView struct {
	ID            uuid.UUID          `json:"id"`
	Status        models.PhotoStatus `json:"status"`
	ObjectKey     string             `json:"object_key"`
	ThumbnailKey  string             `json:"thumbnail_key,omitempty"`
	FacesDetected int                `json:"faces_detected"`
	URL           string             `json:"url"`
	ThumbnailURL  string             `json:"thumbnail_url,omitempty"`
	CreatedAt     time.Time          `json:"created_at"`
	UpdatedAt     time.Time          `json:"updated_at"`
}

// ListPhotos returns one page of an event's photos. Any authenticated caller may
// see them: the event is public to the signed-in.
//
// With mine set, the listing narrows to the photos the caller appears in — the
// query joins the caller's own face rows, so a response cannot contain a photo
// they are not in, and nothing in it says who else is.
func (s *EventService) ListPhotos(ctx context.Context, eventID, callerID uuid.UUID, mine bool, page Page) ([]PhotoView, int64, error) {
	// Reading the event first is what makes a listing of an unknown event a
	// not-found rather than an empty list, and photo_count — which the same
	// query computes — is the total it reports.
	event, err := s.events.FindByID(ctx, eventID)
	if err != nil {
		return nil, 0, translateNotFound(err, interfaces.ErrEventNotFound, ErrEventNotFound)
	}

	page = page.Normalize(s.settings.DefaultPageSize, s.settings.MaxPageSize)

	var caller *uuid.UUID
	if mine {
		caller = &callerID
	}

	photos, err := s.photos.ListByEvent(ctx, eventID, caller, page.Limit, page.Offset)
	if err != nil {
		return nil, 0, err
	}

	views, err := s.photoViews(ctx, photos)
	if err != nil {
		return nil, 0, err
	}

	// The total counts the same rows the page came from. Reporting the event's
	// photo count here would tell a client paging `mine` that there are more
	// photos to fetch and leave it walking pages that never fill.
	_ = event
	total, err := s.photos.CountByEvent(ctx, eventID, caller)
	if err != nil {
		return nil, 0, err
	}

	return views, total, nil
}

// StalePhotos returns the photos of an event whose row changed after since,
// which is what a client polls while its uploads are in flight.
//
// There is no offset here, and there must not be: the query is a "what changed"
// stream ordered by the change itself, and a row that changes between two polls
// would otherwise be skipped or serve twice.
func (s *EventService) StalePhotos(ctx context.Context, eventID uuid.UUID, since time.Time, page Page) ([]PhotoView, error) {
	// The event is read first for the same reason the listing reads it: without
	// this, polling a deleted event answers 200 with an empty list forever and a
	// client waits for progress on something that no longer exists. Every other
	// route that names an event answers 404 for a missing one.
	if _, err := s.events.FindByID(ctx, eventID); err != nil {
		return nil, translateNotFound(err, interfaces.ErrEventNotFound, ErrEventNotFound)
	}

	page = page.Normalize(s.settings.DefaultPageSize, s.settings.MaxPageSize)

	photos, err := s.photos.ListChangedSince(ctx, eventID, since, page.Limit)
	if err != nil {
		return nil, err
	}

	return s.photoViews(ctx, photos)
}

// DeleteEvent removes an event, its photos and the objects behind them.
//
// Owner-only. The object keys are collected before the rows go, because after
// the cascade there is nothing left that names them; the row delete is what the
// request depends on, so a storage failure is logged rather than returned, and
// never undoes it. A failure here leaves objects in the bucket — recoverable,
// and much better than an event that still exists because the bucket was
// briefly unreachable.
func (s *EventService) DeleteEvent(ctx context.Context, eventID, callerID uuid.UUID) error {
	owns, err := s.events.OwnsEvent(ctx, eventID, callerID)
	if err != nil {
		return err
	}
	if !owns {
		return ErrNotOwner
	}

	keys, err := s.events.ListObjectKeys(ctx, eventID)
	if err != nil {
		return err
	}

	if err := s.events.Delete(ctx, eventID); err != nil {
		return translateNotFound(err, interfaces.ErrEventNotFound, ErrEventNotFound)
	}

	for _, key := range keys {
		if err := s.blobs.Delete(ctx, key); err != nil {
			log.Printf("delete event %s: delete object %q: %v", eventID, key, err)
		}
	}

	return nil
}

// photoViews renders photos for the API, signing a URL for each.
//
// A signing failure fails the request rather than returning a listing with holes
// in it: a presign is local computation, so an error here is a configuration or
// credentials problem, and a client that receives photos it cannot display has
// been told something false.
func (s *EventService) photoViews(ctx context.Context, photos []models.Photo) ([]PhotoView, error) {
	views := make([]PhotoView, 0, len(photos))

	for _, photo := range photos {
		url, err := s.blobs.PresignDownload(ctx, photo.ObjectKey, s.settings.UploadURLTTL)
		if err != nil {
			return nil, fmt.Errorf("sign download for photo %s: %w", photo.ID, err)
		}

		view := PhotoView{
			ID:            photo.ID,
			Status:        photo.Status,
			ObjectKey:     photo.ObjectKey,
			ThumbnailKey:  photo.ThumbnailKey,
			FacesDetected: photo.FacesDetected,
			URL:           url,
			CreatedAt:     photo.CreatedAt,
			UpdatedAt:     photo.UpdatedAt,
		}

		if photo.ThumbnailKey != "" {
			thumbnailURL, err := s.blobs.PresignDownload(ctx, photo.ThumbnailKey, s.settings.UploadURLTTL)
			if err != nil {
				return nil, fmt.Errorf("sign thumbnail download for photo %s: %w", photo.ID, err)
			}
			view.ThumbnailURL = thumbnailURL
		}

		views = append(views, view)
	}

	return views, nil
}

// photoObjectKey builds a photo's object key. The convention lives in one place
// because it is a contract with the face-recognition service and with whatever
// has already been written into the bucket: events/<event_id>/<photo_id>.<ext>.
func photoObjectKey(eventID, photoID uuid.UUID, extension string) string {
	return fmt.Sprintf("%s/%s/%s.%s", objectKeyPrefix, eventID, photoID, extension)
}

// validateName trims a requested name and refuses one that cannot be stored.
//
// A name must not contain a separator even though no object key is built from
// it: the rule is that a caller-supplied string never becomes part of a path,
// and enforcing it here means a later change cannot quietly make it one.
func validateName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)

	switch {
	case trimmed == "":
		return "", ErrInvalidName
	case len(trimmed) > maxNameBytes:
		return "", ErrInvalidName
	case strings.Contains(trimmed, "/"):
		return "", ErrInvalidName
	}

	return trimmed, nil
}

// translateNotFound turns a repository's not-found sentinel into this package's,
// and leaves every other error exactly as it is: swallowing an unknown failure
// into a 404 would report a database that is down as a resource that is missing.
func translateNotFound(err, from, to error) error {
	if errors.Is(err, from) {
		return to
	}
	return err
}
