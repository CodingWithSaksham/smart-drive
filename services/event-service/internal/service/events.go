package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// maxNameBytes is the width of the name column. A longer name is refused
	// here rather than by the database, so the client gets a validation error
	// instead of a driver error.
	maxNameBytes = 200

	// Page bounds. They are constants rather than configuration because nothing
	// has needed to change them; a deployment that does can have them promoted.
	defaultPageSize = 50
	maxPageSize     = 200

	// fallbackMaxBatchSize is a guard, not policy: a zero would not fail loudly,
	// it would remove a bound. Configuration validation is where the real value
	// is enforced, and this exists so a caller that skips it cannot turn a
	// missing setting into an unbounded query.
	fallbackMaxBatchSize = 100

	// uploadReasons are the machine-readable failure codes recorded on a photo
	// the upload gate refused.
	reasonTooLarge          = "too_large"
	reasonUnsupportedFormat = "unsupported_format"
	// reasonHashMismatch is bytes that are not the ones the client declared a
	// hash for. The stored hash is what dedup trusts, so it has to be true.
	reasonHashMismatch = "hash_mismatch"
	// reasonNotUploaded is the object the client confirmed is not in storage.
	reasonNotUploaded = "not_uploaded"
	// reasonObjectMissing is a photo whose object has gone since it was
	// confirmed, found by the reconciler rather than by a request.
	reasonObjectMissing = "object_missing"
	// FailureUploadAbandoned is a pending photo nobody confirmed or relinked for
	// the longer of 24 h and the upload URL's lifetime plus an hour, failed by the
	// reconciler's abandoned-upload sweep.
	FailureUploadAbandoned = "upload_abandoned"

	// storageTimeout bounds one object-store call.
	//
	// The request context does carry a deadline — middleware.RequestTimeout
	// installs one on every request — but it is a whole-request backstop, not a
	// per-call budget: a batch that presigns a hundred photos would spend the
	// request's entire allowance on the first stall and leave nothing for the
	// rest. A bucket that accepts a connection and then stalls has to cost one
	// call rather than the request, or enough of them exhaust the database pool
	// behind the handlers and the service stops answering anything at all.
	storageTimeout = 15 * time.Second

	// hashTimeoutBase bounds the one call that downloads a whole object, for an
	// object of hashTimeoutBaseBytes: the default MAX_IMAGE_SIZE_MB of 20 at
	// about 1 MB/s, which storageTimeout is not. See hashTimeoutFor for how it
	// scales.
	hashTimeoutBase      = 25 * time.Second
	hashTimeoutBaseBytes = 20 << 20
)

// hashTimeoutFor is the budget for downloading one object of up to maxBytes: the
// base budget per hashTimeoutBaseBytes, never less than the base, and capped at
// an hour because the arithmetic must not overflow for an absurd limit.
//
// It is derived from the size limit so that raising MAX_IMAGE_SIZE_MB cannot
// leave a legitimate upload unable to finish hashing. The 30s of
// middleware.RequestTimeout is still the real ceiling on a request, so a limit
// past the default also means raising that.
func hashTimeoutFor(maxBytes int64) time.Duration {
	scaled := float64(hashTimeoutBase) * float64(maxBytes) / hashTimeoutBaseBytes
	return max(hashTimeoutBase, time.Duration(min(scaled, float64(time.Hour))))
}

// Caller is the authenticated user a request acts as: the id from the token, and
// whether that token carried the administrator role.
//
// It is what a read is scoped by, and that is why the service takes one at all.
// "Which events and photos may this person see" is a question about rows, so it
// cannot be answered where the token is verified the way the role alone can —
// the answer differs per event, and only the database knows which.
//
// The writes take no Caller. They are administrators' routes, the route table
// enforces that before a handler runs, and a parameter the service would only
// ever be handed one value of is a parameter that documents a rule it is not
// actually holding.
type Caller struct {
	ID    uuid.UUID
	Admin bool
}

// visibleTo is the user whose events and photos this caller may see: themselves
// for an ordinary user, and nil for an administrator, who is shown everything.
//
// Nil is the repositories' spelling of "no filter" — the same one
// PhotoRepository.ListByEvent already takes — so a caller reading either
// interface meets one convention rather than two.
func (c Caller) visibleTo() *uuid.UUID {
	if c.Admin {
		return nil
	}
	return &c.ID
}

// The service's sentinel errors are its contract with the handlers: each one is
// a fact the HTTP layer knows how to answer. Anything not derived from one of
// these is an internal failure, and its text must never reach a client.
var (
	// ErrEventNotFound and ErrPhotoNotFound are the repositories' sentinels,
	// re-exported rather than declared again beside them.
	//
	// A second pair with the same text meant a not-found had to be recognised
	// twice — once per package — with a translation at every boundary, two
	// errors.Is arms in the handler for one failure, and a repository sentinel
	// that reached the handler untranslated answering 500. One value cannot
	// drift from itself.
	ErrEventNotFound = interfaces.ErrEventNotFound
	ErrPhotoNotFound = interfaces.ErrPhotoNotFound
	// ErrEventExists reports that the name is taken.
	ErrEventExists = errors.New("an event with that name already exists")
	// ErrInvalidName reports a name that cannot be stored.
	ErrInvalidName = errors.New("invalid event name")
	// ErrInvalidQuery reports a search text longer than any name can be, which
	// could never match anything.
	ErrInvalidQuery = errors.New("invalid search query")
	// ErrInvalidPage reports a limit or offset that is not a non-negative
	// integer.
	ErrInvalidPage = errors.New("invalid page")
	// ErrInvalidBatch reports a batch a client cannot be given URLs for: no
	// photos, more than the maximum, a declared size that could never be
	// accepted, or a content hash that is missing, malformed or repeated.
	ErrInvalidBatch = errors.New("invalid upload batch")
	// ErrInvalidCover reports a cover request that could never be accepted: a bad
	// size or a malformed hash.
	ErrInvalidCover = errors.New("invalid cover")
	// ErrUploadConflict reports that another request stored the same content
	// first: the unique index on (event, hash) refused the insert, or the pending
	// row being relinked moved on — the abandoned-upload sweep failed it, or a
	// concurrent /complete confirmed it. The client's answer is to ask again, which
	// then sees the stored row as a duplicate or gets a fresh one.
	ErrUploadConflict = errors.New("an upload with that content was stored concurrently")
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
	// UploadChecksumSigning decides whether a new photo's upload link is signed
	// with its hash. Only new rows: a relink follows the row's ChecksumSigned.
	UploadChecksumSigning bool
	// ReconcileInterval is how often the sweeper looks for photos whose job was
	// never published. Zero takes the default; a shorter one exists so a test can
	// watch a tick happen rather than wait five minutes for one.
	ReconcileInterval time.Duration
}

// withDefaults fills in the settings a zero value would turn into a missing
// bound. See the fallback constants.
func (s ServiceSettings) withDefaults() ServiceSettings {
	if s.MaxBatchSize <= 0 {
		s.MaxBatchSize = fallbackMaxBatchSize
	}
	if s.ReconcileInterval <= 0 {
		s.ReconcileInterval = reconcileInterval
	}
	return s
}

// EventService holds the event-service business rules: who may change an event,
// how an upload is confirmed, and what a listing may contain.
//
// Every dependency is one of the interfaces package's contracts, never a
// concrete store, so the rules can be exercised without a database or an object
// store.
//
// Authorization is deliberately not among the rules here, and saying so is worth
// a paragraph because it used to be. Who may reach a route at all is settled by
// the route table — the writes are administrators' alone, by middleware — and
// what a read hands back is narrowed by the Caller the handler passes down. What
// lives here is the shape of an answer, not who is entitled to ask for it.
type EventService struct {
	events   interfaces.EventRepository
	photos   interfaces.PhotoRepository
	faces    interfaces.PhotoFaceRepository
	results  interfaces.ProcessedResultRepository
	blobs    interfaces.Blobs
	jobs     interfaces.JobPublisher
	settings ServiceSettings
}

// NewEventService wires the service.
//
// It returns an error rather than a ready service when the settings are ones the
// service cannot work from, because the alternative is what happened here: a
// bucket that was never passed left every photo stored against no bucket, every
// job refused by the contract for carrying an empty location, and nothing
// failing until the first upload — while the unit tests, which supply their own
// bucket, stayed green.
//
// The three checks below are the settings that have no usable zero. MaxBatchSize
// and ReconcileInterval are absent from this list on purpose: a zero there means
// "unset", withDefaults fills it in, and both are bounds the service can pick
// for itself. These three cannot, because each one is a limit the service
// compares against rather than a preference — a zero admits nothing, so the
// service it builds is one that refuses every request it exists to serve.
//
//   - nothing is stored without a bucket, and the row would not record where it
//     went;
//   - MaxUploadBytes of zero fails `size > 0` for every upload, so the presign
//     endpoint answers 400 to each one and the client is told its file is too
//     large, whatever its size;
//   - UploadURLTTL of zero leaves the service with no stated lifetime for the
//     URLs it hands out, and the value quietly falls back to whatever the store
//     was built with instead of the one the caller set.
//
// All three are reachable from configuration alone — the config loader rejects
// each of them — but this constructor is public and takes a struct, so a caller
// that builds settings itself never passes through that loader. Refusing here is
// what keeps a misconfiguration at construction rather than at the first upload,
// where it reads as a client error.
func NewEventService(
	events interfaces.EventRepository,
	photos interfaces.PhotoRepository,
	faces interfaces.PhotoFaceRepository,
	results interfaces.ProcessedResultRepository,
	blobs interfaces.Blobs,
	jobs interfaces.JobPublisher,
	settings ServiceSettings,
) (*EventService, error) {
	switch {
	case settings.Bucket == "":
		return nil, errors.New("event-service: a bucket is required")
	case settings.MaxUploadBytes <= 0:
		return nil, errors.New("event-service: a positive MaxUploadBytes is required, since a limit of zero admits no upload")
	case settings.UploadURLTTL <= 0:
		return nil, errors.New("event-service: a positive UploadURLTTL is required, since a lifetime of zero is not one the service can hand out")
	}

	return &EventService{
		events:   events,
		photos:   photos,
		faces:    faces,
		results:  results,
		blobs:    blobs,
		jobs:     jobs,
		settings: settings.withDefaults(),
	}, nil
}

// requireEvent reports ErrEventNotFound unless the event is there.
//
// It asks whether the row exists rather than reading it, and that distinction is
// worth more than it looks. Reading an event computes its photo_count in the
// same statement — a count over its uploaded, queued and completed photos — and
// the callers below discard everything except the answer to "is it there?". On
// an event of tens of thousands of photos, that aggregate ran before a single
// upload URL had been signed.
func (s *EventService) requireEvent(ctx context.Context, eventID uuid.UUID) error {
	exists, err := s.events.Exists(ctx, eventID)
	if err != nil {
		return err
	}
	if !exists {
		return ErrEventNotFound
	}
	return nil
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
//
// What it returns depends on who is asking: an administrator sees the catalogue,
// an ordinary user sees the events they appear in. The total is filtered with
// the page, so a client paging through is never promised a page the query would
// then refuse.
//
// A non-empty query narrows both to events whose name contains it, on top of
// visibility rather than instead of it.
func (s *EventService) List(ctx context.Context, caller Caller, query string, page Page) ([]models.Event, int64, error) {
	page = page.Normalize(defaultPageSize, maxPageSize)

	query = strings.TrimSpace(query)
	if len(query) > maxNameBytes {
		return nil, 0, ErrInvalidQuery
	}

	visibleTo := caller.visibleTo()

	events, err := s.events.List(ctx, query, page.Limit, page.Offset, visibleTo)
	if err != nil {
		return nil, 0, err
	}

	total, err := s.events.Count(ctx, query, visibleTo)
	if err != nil {
		return nil, 0, err
	}

	for i := range events {
		if err := s.signCover(ctx, &events[i]); err != nil {
			return nil, 0, err
		}
	}

	return events, total, nil
}

// Get returns one event, if this caller may see it.
//
// An event an ordinary user does not appear in is answered exactly as one that
// never existed, and the filter is part of the lookup rather than a check after
// it: there is no moment here where the row is known to exist and then withheld,
// which is what keeps the two answers from being told apart by timing or by
// anything else.
func (s *EventService) Get(ctx context.Context, id uuid.UUID, caller Caller) (*models.Event, error) {
	event, err := s.events.FindByID(ctx, id, caller.visibleTo())
	if err != nil {
		return nil, err
	}
	if err := s.signCover(ctx, event); err != nil {
		return nil, err
	}
	return event, nil
}

// signCover sets CoverURL on an event that has a cover. As in photoViews, a
// signing failure fails the request: it is a configuration problem, and a
// listing with holes in it would report covers as missing when they are not.
func (s *EventService) signCover(ctx context.Context, event *models.Event) error {
	if event.CoverKey == "" {
		return nil
	}

	signCtx, cancelSign := storageCtx(ctx)
	defer cancelSign()

	url, err := s.blobs.PresignDownload(signCtx, event.CoverBucket, event.CoverKey, s.settings.UploadURLTTL)
	if err != nil {
		return fmt.Errorf("sign cover download for event %s: %w", event.ID, err)
	}
	event.CoverURL = url
	return nil
}

// coverUploadGrace is how long a pending cover's row outlives its link, so a PUT
// that started just before the link expired has finished before the sweep looks.
const coverUploadGrace = 10 * time.Minute

// coverLinkLifetime is how long after being signed a cover's upload link can still
// put an object in storage. A row kept this long outlives every link signed before
// the row was written.
func (s *EventService) coverLinkLifetime() time.Duration {
	return s.settings.UploadURLTTL + coverUploadGrace
}

// CoverUpload is where a client sends a cover, and the id that confirms it.
type CoverUpload struct {
	UploadID uuid.UUID                   `json:"upload_id"`
	Upload   *interfaces.PresignedUpload `json:"upload"`
}

// RequestCover records a new upload and returns a presigned PUT for a key no other
// upload will ever use, so viewers keep the current cover until CompleteCover has
// judged the new bytes.
//
// The checksum is signed whatever UploadChecksumSigning says: it is what stops the
// link writing other bytes between the check at /cover/complete and the promotion.
//
// The row is written first so that no link exists without one. A presign that then
// fails leaves a row with no object, which the sweep removes.
func (s *EventService) RequestCover(ctx context.Context, eventID uuid.UUID, sizeBytes int64, checksumSHA256 string) (*CoverUpload, error) {
	if err := s.requireEvent(ctx, eventID); err != nil {
		return nil, err
	}
	if sizeBytes <= 0 || sizeBytes > s.settings.MaxUploadBytes || !utils.ValidSHA256(checksumSHA256) {
		return nil, ErrInvalidCover
	}

	uploadID := uuid.New()
	key := objectkey.Cover(eventID, uploadID)
	row := models.CoverObject{ID: uploadID, EventID: eventID, Bucket: s.settings.Bucket, ObjectKey: key}
	if err := s.events.CreateCoverUpload(ctx, row, s.coverLinkLifetime()); err != nil {
		return nil, err
	}

	presignCtx, cancelPresign := storageCtx(ctx)
	defer cancelPresign()

	upload, err := s.blobs.PresignUpload(presignCtx, s.settings.Bucket, key, sizeBytes, checksumSHA256)
	if err != nil {
		return nil, err
	}
	return &CoverUpload{UploadID: uploadID, Upload: upload}, nil
}

// CompleteCover confirms one upload through the same gate a photo passes and makes
// it the event's cover. A refusal leaves the live cover alone, and nothing here
// deletes an object: that is the sweep's, once a row says the object is due.
func (s *EventService) CompleteCover(ctx context.Context, eventID, uploadID uuid.UUID) (*models.Event, error) {
	event, err := s.events.FindByID(ctx, eventID, nil)
	if err != nil {
		return nil, err
	}
	// Already the cover, so this is a retry of a completion that succeeded.
	key := objectkey.Cover(eventID, uploadID)
	if event.CoverKey == key {
		if err := s.signCover(ctx, event); err != nil {
			return nil, err
		}
		return event, nil
	}

	upload, err := s.events.FindCoverUpload(ctx, eventID, uploadID)
	if errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		// A concurrent completion of this upload removes the row as it promotes it,
		// so the event is read again before the upload is called missing.
		event, err = s.events.FindByID(ctx, eventID, nil)
		if err != nil {
			return nil, err
		}
		if event.CoverKey != key {
			return nil, &UploadRejection{Reason: reasonNotUploaded}
		}
		if err := s.signCover(ctx, event); err != nil {
			return nil, err
		}
		return event, nil
	}
	if err != nil {
		return nil, err
	}

	statCtx, cancelStat := storageCtx(ctx)
	size, err := s.blobs.Stat(statCtx, upload.Bucket, upload.ObjectKey)
	cancelStat()
	if err != nil {
		if errors.Is(err, interfaces.ErrObjectNotFound) {
			// Nothing landed, so nothing changes: the same link can be retried.
			return nil, &UploadRejection{Reason: reasonNotUploaded}
		}
		return nil, fmt.Errorf("stat cover %q: %w", upload.ObjectKey, err)
	}
	if size > s.settings.MaxUploadBytes {
		return nil, s.refuseCover(ctx, upload, reasonTooLarge)
	}

	readCtx, cancelRead := storageCtx(ctx)
	prefix, err := s.blobs.ReadPrefix(readCtx, upload.Bucket, upload.ObjectKey, signatureBytes)
	cancelRead()
	if err != nil {
		return nil, fmt.Errorf("read cover prefix %q: %w", upload.ObjectKey, err)
	}
	if !acceptedImage(prefix) {
		log.Printf("complete cover: event %s holds %s, which is not an accepted image",
			eventID, http.DetectContentType(prefix))
		return nil, s.refuseCover(ctx, upload, reasonUnsupportedFormat)
	}

	if err := s.events.PromoteCover(ctx, eventID, uploadID, s.coverLinkLifetime()); err != nil {
		if errors.Is(err, interfaces.ErrCoverUploadNotFound) {
			return nil, &UploadRejection{Reason: reasonNotUploaded}
		}
		return nil, err
	}

	event, err = s.events.FindByID(ctx, eventID, nil)
	if err != nil {
		return nil, err
	}
	if err := s.signCover(ctx, event); err != nil {
		return nil, err
	}
	return event, nil
}

// refuseCover makes a refused upload's row due. A row that cannot be marked falls
// due by itself once its link has expired, so the verdict still stands.
func (s *EventService) refuseCover(ctx context.Context, upload *models.CoverObject, reason string) error {
	if err := s.events.RefuseCoverUpload(ctx, upload.EventID, upload.ID); err != nil {
		log.Printf("complete cover: mark rejected upload %s due: %v", upload.ID, err)
	}
	return &UploadRejection{Reason: reason}
}

// UploadRequest is one photo a client is about to send.
//
// Both sizes are declared because a presigned PUT signs the content length into
// the URL — there is no policy document to carry a range, so the client has to
// say what it will send before it is given somewhere to send it. A thumbnail is
// optional, and zero means the client is not sending one.
//
// SHA256 is the standard base64 of the SHA-256 of the original's bytes. It is
// what a duplicate is recognised by, so it is required.
type UploadRequest struct {
	SizeBytes      int64
	ThumbnailBytes int64
	SHA256         string
}

// UploadBatch is one batch of presigned uploads.
//
// The batch id is stored on every row the batch creates, and labels the response
// so a client can match a completion to the batch that asked for it. Uploads is
// index-aligned with the request that asked for it.
type UploadBatch struct {
	BatchID uuid.UUID `json:"batch_id"`
	EventID uuid.UUID `json:"event_id"`
	// ExpiresInSeconds is how long the presigned URLs below stay valid, so a
	// client can tell when to ask again rather than learning from a failure.
	ExpiresInSeconds int            `json:"expires_in_seconds"`
	Uploads          []UploadTarget `json:"uploads"`
}

// UploadTarget is one photo a batch expects, and where to put it.
//
// A duplicate has no upload: the content is already stored, so there is nothing
// to send. It names the existing photo and the state that photo has reached.
type UploadTarget struct {
	PhotoID   uuid.UUID                   `json:"photo_id"`
	ObjectKey string                      `json:"object_key,omitempty"`
	Upload    *interfaces.PresignedUpload `json:"upload,omitempty"`

	Duplicate bool               `json:"duplicate,omitempty"`
	Status    models.PhotoStatus `json:"status,omitempty"`

	// ThumbnailKey and Thumbnail are present only when the client declared a
	// thumbnail size. The key is derived here for the same reason the original's
	// is: a caller-supplied key is what lets one upload overwrite another
	// photo's object, or reach outside the event's prefix.
	ThumbnailKey string                      `json:"thumbnail_key,omitempty"`
	Thumbnail    *interfaces.PresignedUpload `json:"thumbnail,omitempty"`
}

// RequestUploads creates one pending photo per declared size and returns a
// presigned upload for each, so the browser can send the bytes straight to
// storage.
//
// A photo whose content hash the event already holds is not created again: one
// still pending is handed fresh URLs for its existing row, and one past the
// upload is reported as a duplicate with nothing to send. A failed photo does
// not count — the unique index excludes it, so the same bytes may be retried.
//
// Adding to an event is an administrator's, which the route established before
// this was reached.
//
// The sizes arrive from the client because a presigned PUT signs the content
// length into the URL — there is no policy document to carry a range, so the
// only pre-upload size check is the one the client declares. That declaration is
// therefore checked here and checked again against the stored object by
// CompleteUpload, which is what sees what actually landed.
//
// The event is checked first because nothing below proves it exists: the photos
// are inserted against its id, so an id naming no event reaches the database as
// a foreign-key violation and comes back a 500 for what is really a 404.
func (s *EventService) RequestUploads(ctx context.Context, eventID uuid.UUID, sizes []UploadRequest) (*UploadBatch, error) {
	if err := s.requireEvent(ctx, eventID); err != nil {
		return nil, err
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
	hashes := make([]string, 0, len(sizes))
	seen := make(map[string]bool, len(sizes))
	for _, request := range sizes {
		if request.SizeBytes <= 0 || request.SizeBytes > s.settings.MaxUploadBytes {
			return nil, ErrInvalidBatch
		}
		// A thumbnail is optional, so zero means none; a size that is present
		// but impossible is a client bug rather than an omission.
		if request.ThumbnailBytes < 0 || request.ThumbnailBytes > s.settings.MaxUploadBytes {
			return nil, ErrInvalidBatch
		}
		// The hash is refused when empty before any lookup, because "" would match
		// every row that predates the column.
		if !utils.ValidSHA256(request.SHA256) || seen[request.SHA256] {
			return nil, ErrInvalidBatch
		}
		seen[request.SHA256] = true
		hashes = append(hashes, request.SHA256)
	}

	// One lookup for the whole batch. Keyed by hash because the repository
	// answers in no particular order.
	found, err := s.photos.FindByHashes(ctx, eventID, hashes)
	if err != nil {
		return nil, err
	}
	stored := make(map[string]models.Photo, len(found))
	for _, photo := range found {
		stored[photo.ContentSHA256] = photo
	}

	// Presigning comes first, and the batch is only written once every URL has
	// been signed. The other order leaves rows behind when a presign fails —
	// rows in `pending` that no client can confirm, because it was never given
	// their ids, and that sit for a day before the abandoned-upload sweep fails them.
	batch := &UploadBatch{
		BatchID:          uuid.New(),
		EventID:          eventID,
		ExpiresInSeconds: int(s.settings.UploadURLTTL.Seconds()),
		Uploads:          make([]UploadTarget, 0, len(sizes)),
	}

	var created []models.Photo
	for _, request := range sizes {
		photo, exists := stored[request.SHA256]
		switch {
		case exists && photo.Status != models.PhotoStatusPending:
			// Already past the upload: the bytes are in storage and the client
			// has nothing to send. Reported in place so the response stays
			// aligned with the request.
			batch.Uploads = append(batch.Uploads, UploadTarget{
				PhotoID: photo.ID, Duplicate: true, Status: photo.Status,
			})
			continue

		case !exists:
			photoID := uuid.New()
			photo = models.Photo{
				ID:      photoID,
				EventID: eventID,
				Bucket:  s.settings.Bucket,
				// The key is built from ids, never from anything the client sent:
				// a caller-supplied name is what lets one upload overwrite another.
				ObjectKey: objectkey.Original(eventID, photoID, objectkey.DefaultExtension),
				// Set now rather than when the job is published. A result is
				// correlated by this key, and a fast peer can answer before the
				// publish that would have written it returns — the result would find
				// no row, be refused as permanently unappliable, and be deleted.
				JobKey:         contract.JobKey(eventID, photoID),
				ContentSHA256:  request.SHA256,
				ChecksumSigned: s.settings.UploadChecksumSigning,
				BatchID:        &batch.BatchID,
				Status:         models.PhotoStatusPending,
			}
			created = append(created, photo)

		default:
			// The hash is a pending row — a batch whose PUT never landed or was
			// never confirmed. It is handed fresh URLs for its own row rather than
			// a second row, which the unique index would refuse, and touched so the
			// abandoned-upload sweep does not delete what this client is about to send.
			// An untouched row left pending since the lookup — failed by the sweep, or
			// confirmed by a concurrent /complete. URLs for it would orphan the bytes
			// or overwrite confirmed ones, and the retry sees the row as it now is.
			touched, err := s.photos.TouchPending(ctx, photo.ID)
			if err != nil {
				return nil, err
			}
			if !touched {
				return nil, ErrUploadConflict
			}
		}

		// The row decides, not the setting, so a relink keeps the promise the row
		// was created with: CompleteUpload skips the download for a flagged row, and
		// an unsigned link to one would let unverified bytes through.
		checksum := ""
		if photo.ChecksumSigned {
			checksum = photo.ContentSHA256
		}

		presignCtx, cancelPresign := storageCtx(ctx)
		upload, err := s.blobs.PresignUpload(presignCtx, photo.Bucket, photo.ObjectKey, request.SizeBytes, checksum)
		cancelPresign()
		if err != nil {
			return nil, err
		}

		target := UploadTarget{
			PhotoID:   photo.ID,
			ObjectKey: photo.ObjectKey,
			Upload:    upload,
		}

		if request.ThumbnailBytes > 0 {
			thumbnailKey := objectkey.Thumbnail(eventID, photo.ID)
			thumbnailCtx, cancelThumbnail := storageCtx(ctx)
			thumbnail, err := s.blobs.PresignUpload(thumbnailCtx, photo.Bucket, thumbnailKey, request.ThumbnailBytes, "")
			cancelThumbnail()
			if err != nil {
				return nil, err
			}
			target.ThumbnailKey = thumbnailKey
			target.Thumbnail = thumbnail
		}

		batch.Uploads = append(batch.Uploads, target)
	}

	// One statement for the whole batch, and the last thing that happens: a
	// half-created batch would hand out URLs for rows that do not exist, and a
	// batch created for URLs that were never signed is a set of rows nothing
	// can ever confirm. A batch of nothing but duplicates and re-links inserts
	// nothing, and an empty insert is an error.
	if len(created) > 0 {
		if err := s.photos.CreateBatch(ctx, created); err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return nil, ErrUploadConflict
			}
			return nil, err
		}
	}

	return batch, nil
}

// CompleteUpload confirms that an uploaded object exists and is an image, which
// is what moves a photo out of pending.
//
// The photo is read and held against the event before anything else, and a photo
// of another event is answered exactly as a photo id that was never used: saying
// which of the two it is would confirm an object this caller has no claim on.
func (s *EventService) CompleteUpload(ctx context.Context, eventID, photoID uuid.UUID) (*models.Photo, error) {
	photo, err := s.photos.FindByID(ctx, photoID)
	if err != nil {
		return nil, err
	}
	if photo.EventID != eventID {
		// A real photo of another event is answered exactly as a photo that does
		// not exist: saying which of the two it is would confirm the existence
		// of an object this caller has no claim on.
		return nil, ErrPhotoNotFound
	}

	// Every check of the stored object below belongs to a pending photo (or a
	// failed one, whose refusal still has to stand). A photo already confirmed
	// was verified then, and the object may have been overwritten since: failing
	// or deleting it now would take away bytes a peer may be reading. So a retry
	// reads nothing from storage and answers the row as it is — except that an
	// `uploaded` photo is one whose publish failed, which still wants its job.
	switch photo.Status {
	case models.PhotoStatusUploaded:
		return s.publishUploaded(ctx, photo)
	case models.PhotoStatusQueued, models.PhotoStatusCompleted:
		return photo, nil
	}

	// The size check that sees what actually landed. The presign signed the
	// length the client declared; this is the object that exists, so a client
	// that lied about it is caught here rather than downstream.
	statCtx, cancelStat := storageCtx(ctx)
	size, err := s.blobs.Stat(statCtx, photo.Bucket, photo.ObjectKey)
	cancelStat()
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
		return s.rejectUpload(ctx, photo, reasonTooLarge)
	}

	// A ranged read of the head, not a download: the gate is here to refuse a
	// non-image before a job is queued, and the peer is the authority on whether
	// the bytes decode.
	readCtx, cancelRead := storageCtx(ctx)
	prefix, err := s.blobs.ReadPrefix(readCtx, photo.Bucket, photo.ObjectKey, signatureBytes)
	cancelRead()
	if err != nil {
		return nil, fmt.Errorf("read object prefix %q: %w", photo.ObjectKey, err)
	}
	if !acceptedImage(prefix) {
		log.Printf("complete upload: photo %s holds %s, which the pipeline does not carry",
			photo.ID, http.DetectContentType(prefix))
		return s.rejectUpload(ctx, photo, reasonUnsupportedFormat)
	}

	// Last of the checks on the object itself because it is the only one that
	// reads every byte. A photo with no declared hash predates the column and has
	// nothing to be checked against. Only a pending photo is verified: a photo
	// confirmed already was verified then (see the switch above), and a failed one
	// is not worth another download. Failing the photo, rather than leaving it
	// pending, is what keeps the stored hash true: a client that sent other bytes
	// than it declared must ask again, and a failed row leaves the unique index.
	// A row flagged ChecksumSigned is skipped: storage checked the digest at the PUT.
	if photo.Status == models.PhotoStatusPending && photo.ContentSHA256 != "" && !photo.ChecksumSigned {
		hashCtx, cancelHash := context.WithTimeout(ctx, hashTimeoutFor(s.settings.MaxUploadBytes))
		actual, err := s.blobs.SHA256(hashCtx, photo.Bucket, photo.ObjectKey)
		cancelHash()
		if errors.Is(err, interfaces.ErrObjectNotFound) {
			// Gone since the Stat above: the same fact, so the same answer.
			return nil, &UploadRejection{Reason: reasonNotUploaded}
		}
		if err != nil {
			return nil, fmt.Errorf("hash object %q: %w", photo.ObjectKey, err)
		}
		if actual != photo.ContentSHA256 {
			log.Printf("complete upload: photo %s holds bytes that do not match its declared hash", photo.ID)
			return s.rejectUpload(ctx, photo, reasonHashMismatch)
		}
	}

	// Looked for before the status moves, so a failure here leaves the photo
	// confirmable again rather than recording a confirmation for a thumbnail
	// that was dropped. A thumbnail is optional, and its absence is not a
	// failure: the grid view falls back to the original.
	thumbnailKey := objectkey.Thumbnail(photo.EventID, photo.ID)
	present, err := thumbnailPresent(ctx, s.blobs, photo.Bucket, thumbnailKey, s.settings.MaxUploadBytes)
	if err != nil {
		return nil, err
	}

	// Sniffed here, before the status moves, because this is the only check the
	// key gets before it is recorded below. The window that remains is a client
	// overwriting the object between this read and the row update, and closing
	// that needs object versioning rather than a second read.
	if present {
		// The thumbnail is an object in the same bucket and passes the same gate.
		// Without this the one format check in the pipeline is the one a client
		// skips by declaring a thumbnail, and the bucket ends up holding bytes
		// the README says are decided by sniffing.
		thumbCtx, cancelThumb := storageCtx(ctx)
		thumbPrefix, readErr := s.blobs.ReadPrefix(thumbCtx, photo.Bucket, thumbnailKey, signatureBytes)
		cancelThumb()
		if readErr != nil {
			return nil, fmt.Errorf("read thumbnail prefix %q: %w", thumbnailKey, readErr)
		}

		if !acceptedImage(thumbPrefix) {
			log.Printf("complete upload: thumbnail %q holds %s; dropping it",
				thumbnailKey, http.DetectContentType(thumbPrefix))
			dropCtx, cancelDrop := storageCtx(ctx)
			if delErr := s.blobs.Delete(dropCtx, photo.Bucket, thumbnailKey); delErr != nil {
				log.Printf("complete upload: delete rejected thumbnail %q: %v", thumbnailKey, delErr)
			}
			cancelDrop()
			present = false
		}
	}

	// Recorded while the photo is still pending, because a retry of an `uploaded`
	// photo reads no storage and could never record it: a failure here has to leave
	// the confirmation repeatable. The key is cleared as well as set, since an
	// earlier attempt may have recorded a thumbnail this one has just dropped.
	if photo.Status == models.PhotoStatusPending {
		verdict := ""
		if present {
			verdict = thumbnailKey
		}
		if photo.ThumbnailKey != verdict {
			if err := s.photos.SetThumbnail(ctx, photo.ID, verdict); err != nil {
				return nil, err
			}
			photo.ThumbnailKey = verdict
		}
	}

	if err := s.photos.MarkUploaded(ctx, photo.ID); err != nil {
		if !errors.Is(err, interfaces.ErrIllegalTransition) {
			return nil, err
		}

		// The row has already moved past what this transition requires, which
		// for a confirmation means a concurrent one already succeeded, having
		// moved the row after this request read it pending. Answering a conflict
		// would report a failure for work that is done, and no later call could
		// re-confirm it.
		current, readErr := s.photos.FindByID(ctx, photo.ID)
		if readErr != nil {
			return nil, err
		}
		if current.Status == models.PhotoStatusFailed {
			// A rejected upload is not a success to report, so the refusal
			// stands.
			return nil, err
		}
		return current, nil
	}

	// The row is the authority, and the response is read back from it below: the
	// writes above move columns this value does not carry — queued_at,
	// updated_at, a cleared failure_code — so a client comparing this body with a
	// later listing would otherwise see two different rows for one state. The
	// patches here are what the response falls back to if that read fails.
	photo.Status = models.PhotoStatusUploaded

	return s.publishUploaded(ctx, photo)
}

// publishUploaded publishes the job of an `uploaded` photo and records it as
// queued. It is the end of a first confirmation and the whole of a retry.
func (s *EventService) publishUploaded(ctx context.Context, photo *models.Photo) (*models.Photo, error) {
	// The job is published only now: the object exists and the row is committed,
	// so a message on the queue always names something that can be fetched. It is
	// built by the same helper the reconciler uses, so the message a sweep
	// republishes is the one this publish attempted.
	job := jobFor(*photo)
	if err := s.jobs.PublishJob(ctx, job); err != nil {
		// A publish failure is not the client's problem and not a reason to fail
		// the confirmation: the bytes are stored and the row is committed, and
		// asking for a re-upload would send them again for nothing. The photo
		// stays `uploaded`, which is exactly the state the reconciler sweeps —
		// so the work is delayed, not lost, and the response says uploaded
		// rather than claiming it is queued.
		log.Printf("complete upload: publish job for photo %s: %v", photo.ID, err)
		return s.currentPhoto(ctx, photo), nil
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

	return s.currentPhoto(ctx, photo), nil
}

// storageCtx bounds one object-store call. Every caller cancels it rather than
// deferring inside a loop, so a batch of a hundred photos holds one timer at a
// time rather than a hundred.
func storageCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, storageTimeout)
}

// currentPhoto reads a row back after writing to it, so the caller of a write is
// handed the row as it is rather than as it was when the request read it.
//
// A read that fails is not worth failing the request over: the work is done and
// committed, and the value in hand is only missing the columns the write added.
func (s *EventService) currentPhoto(ctx context.Context, photo *models.Photo) *models.Photo {
	if current, err := s.photos.FindByID(ctx, photo.ID); err == nil {
		return current
	}
	return photo
}

// signatureBytes is how much of an object's head the format check reads.
//
// http.DetectContentType needs no more than the longest signature it knows, and
// WebP's is fourteen bytes: "RIFF", four length bytes, then "WEBP". A shorter
// read would refuse every WebP as an unknown type.
const signatureBytes = 16

// acceptedImage reports whether the leading bytes are a format the pipeline
// carries.
//
// The sniffer is the standard library's: it already knows exactly these four,
// and it is maintained with the language rather than beside it. The set is the
// one both ends can read — the browser that displays a photo and the peer that
// decodes it — so HEIC, AVIF, TIFF and BMP are converted client-side before
// upload and RAW is refused outright.
func acceptedImage(prefix []byte) bool {
	switch http.DetectContentType(prefix) {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

// thumbnailPresent reports whether a thumbnail landed and is usable.
//
// A missing one is the ordinary case — the client is not obliged to send a
// downscaled copy — so a lookup failure of any kind means "no thumbnail" rather
// than an error the caller has to handle. An oversized one is deleted, for the
// same reason a rejected original is.
func thumbnailPresent(ctx context.Context, blobs interfaces.Blobs, bucket, key string, maxBytes int64) (bool, error) {
	// Bounded like every other object-store call: this lookup used to be the one
	// that inherited whatever the request context carried, which is a whole
	// request's budget rather than one call's.
	statCtx, cancelStat := storageCtx(ctx)
	size, err := blobs.Stat(statCtx, bucket, key)
	cancelStat()
	switch {
	case errors.Is(err, interfaces.ErrObjectNotFound):
		// The ordinary case: a client is not obliged to send a downscaled copy.
		return false, nil
	case err != nil:
		// A bucket that refused or timed out is not a thumbnail that is absent.
		// Treating it as absent drops bytes that did land, and nothing later
		// goes looking for them: the key is derived, so no row records it.
		return false, fmt.Errorf("look up thumbnail %q: %w", key, err)
	case size > maxBytes:
		log.Printf("complete upload: thumbnail %q is %d bytes, over the limit; deleting it", key, size)
		deleteCtx, cancelDelete := storageCtx(ctx)
		if err := blobs.Delete(deleteCtx, bucket, key); err != nil {
			log.Printf("complete upload: delete oversized thumbnail %q: %v", key, err)
		}
		cancelDelete()
		return false, nil
	default:
		return true, nil
	}
}

// rejectUpload removes an object that failed the gate and records why.
//
// The delete is what keeps a rejected upload from leaving an orphan: the row
// still points at its key, so bytes nothing will ever process would otherwise
// stay in the bucket, invisible to the API and paid for forever.
//
// The row is claimed first, with a pending -> failed update, and the objects are
// only deleted by the caller that won it. Deleting first let a slow rejection
// remove the objects of a concurrent confirmation that had already verified and
// published them, and then fail the row that confirmation had moved on. A caller
// that lost the claim answers from the row as it now is, the way the idempotent
// branch of a retried confirmation does.
func (s *EventService) rejectUpload(ctx context.Context, photo *models.Photo, reason string) (*models.Photo, error) {
	claimed, err := s.photos.FailPending(ctx, photo.ID, reason)
	if err != nil {
		// The client is told the truth — the upload was refused — even when the
		// row cannot be marked. The alternative, a 500, would hide a rejection
		// the bytes actually earned. Nothing is deleted: without the claim there
		// is no proof the objects are still this rejection's to remove, and the
		// row stays pending: a retried /complete re-rejects it, or the
		// abandoned-upload sweep removes the bytes after at least 24 h.
		log.Printf("complete upload: mark photo %s failed: %v", photo.ID, err)
		return nil, &UploadRejection{Reason: reason}
	}
	if !claimed {
		current, readErr := s.photos.FindByID(ctx, photo.ID)
		if readErr != nil || current.Status == models.PhotoStatusFailed {
			return nil, &UploadRejection{Reason: reason}
		}
		// A peer confirmed these bytes first, so they are its to keep.
		return current, nil
	}

	s.deleteUploadObjects(ctx, photo, "complete upload: delete rejected object")
	return nil, &UploadRejection{Reason: reason}
}

// deleteUploadObjects removes both objects a client may have PUT for a photo
// whose row the caller has claimed as failed.
//
// Both, because the thumbnail's key is derived rather than stored, so this is the
// only place that knows to remove it — the row never recorded it, and nothing
// enumerating stored keys would find it.
func (s *EventService) deleteUploadObjects(ctx context.Context, photo *models.Photo, logPrefix string) {
	for _, key := range []string{photo.ObjectKey, objectkey.Thumbnail(photo.EventID, photo.ID)} {
		deleteCtx, cancelDelete := storageCtx(ctx)
		if err := s.blobs.Delete(deleteCtx, photo.Bucket, key); err != nil {
			// Best effort. The row is failed either way, and failing the caller
			// here would leave the object behind anyway.
			log.Printf("%s %q: %v", logPrefix, key, err)
		}
		cancelDelete()
	}
}

// PhotoView is one photo as the API reports it.
//
// The URLs are short-lived and signed here rather than stored: the bucket is
// private, and a URL that outlives the request is a credential that leaks into
// browser history, chat logs and screenshots.
type PhotoView struct {
	ID     uuid.UUID          `json:"id"`
	Status models.PhotoStatus `json:"status"`
	// FailureCode is the machine-readable reason a photo failed — object_missing
	// from the reconciler, upload_abandoned from its abandoned-upload sweep,
	// too_large or unsupported_format from the upload gate,
	// processing_failed from the peer. Without it a failed photo is a state with
	// no explanation: the 422 that carried the reason at confirmation time is
	// long past by the time a client lists the event.
	FailureCode   string    `json:"failure_code,omitempty"`
	ObjectKey     string    `json:"object_key"`
	ThumbnailKey  string    `json:"thumbnail_key,omitempty"`
	FacesDetected int       `json:"faces_detected"`
	URL           string    `json:"url"`
	ThumbnailURL  string    `json:"thumbnail_url,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// ListPhotos returns one page of an event's photos.
//
// What comes back depends on who is asking. An administrator sees the event's
// photos, and mine narrows that to the ones they appear in. An ordinary user
// sees only the photos they appear in, whatever they asked for: that filter is
// not a preference they can decline, because the alternative to it is every
// photo anybody ever uploaded to the event.
//
// Either listing joins the caller's own face rows, so a response cannot contain
// a photo they are not in, and nothing in it says who else is.
func (s *EventService) ListPhotos(ctx context.Context, eventID uuid.UUID, caller Caller, mine bool, page Page) ([]PhotoView, int64, error) {
	// Read for its existence and its visibility in one question: an event this
	// caller does not appear in answers as a not-found, exactly as one that never
	// existed. photo_count, which the same query computes, is a property of the
	// event and is reported whole.
	if _, err := s.events.FindByID(ctx, eventID, caller.visibleTo()); err != nil {
		return nil, 0, err
	}

	page = page.Normalize(defaultPageSize, maxPageSize)

	var scope *uuid.UUID
	switch {
	case !caller.Admin:
		scope = &caller.ID
	case mine:
		scope = &caller.ID
	}

	photos, err := s.photos.ListByEvent(ctx, eventID, scope, page.Limit, page.Offset)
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
	total, err := s.photos.CountByEvent(ctx, eventID, scope)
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
func (s *EventService) StalePhotos(ctx context.Context, eventID uuid.UUID, since time.Time, after uuid.UUID, page Page) ([]PhotoView, error) {
	// The event is checked first for the same reason the listing reads it:
	// without this, polling a deleted event answers 200 with an empty list
	// forever and a client waits for progress on something that no longer
	// exists. Every other route that names an event answers 404 for a missing
	// one.
	//
	// Nothing about the event is read, and deliberately: this route is an
	// administrator's throughout — it reports what changed during an upload, and
	// only an administrator uploads — so there is no filter to apply and no
	// field to hand back.
	if err := s.requireEvent(ctx, eventID); err != nil {
		return nil, err
	}

	page = page.Normalize(defaultPageSize, maxPageSize)

	photos, err := s.photos.ListChangedSince(ctx, eventID, since, after, page.Limit)
	if err != nil {
		return nil, err
	}

	return s.photoViews(ctx, photos)
}

// DeleteEvent removes an event, its photos and the objects behind them.
//
// The object keys are collected before the rows go, because after
// the cascade there is nothing left that names them; the row delete is what the
// request depends on, so a storage failure is logged rather than returned, and
// never undoes it. A failure here leaves objects in the bucket — recoverable,
// and much better than an event that still exists because the bucket was
// briefly unreachable.
func (s *EventService) DeleteEvent(ctx context.Context, eventID uuid.UUID) error {
	// No existence check of its own: ListObjectKeys answers empty for an event
	// that is not there, and the guarded delete below is what reports the
	// not-found — the same one a delete of an already-deleted event answers.
	objects, err := s.events.ListObjectKeys(ctx, eventID)
	if err != nil {
		return err
	}

	cover, err := s.events.Delete(ctx, eventID, s.coverLinkLifetime())
	if err != nil {
		return err
	}

	// Only the live cover: an upload still pending keeps its row, and the sweep
	// removes its object once no link can write to it.
	if cover.Key != "" {
		objects = append(objects, cover)
	}

	// Grouped by the bucket each object was actually stored in, because that is
	// the bucket the job told the peer to fetch from — not whichever one
	// configuration points at today.
	byBucket := make(map[string][]string, 1)
	for _, object := range objects {
		byBucket[object.Bucket] = append(byBucket[object.Bucket], object.Key)
	}

	// One batch rather than one request per object: an event of five hundred
	// photos would otherwise be five hundred sequential round trips, held
	// inside a request the client is waiting on and has long since given up.
	deleteCtx, cancelDelete := storageCtx(ctx)
	defer cancelDelete()

	for bucket, keys := range byBucket {
		if err := s.blobs.DeleteMany(deleteCtx, bucket, keys); err != nil {
			log.Printf("delete event %s: delete from %q: %v", eventID, bucket, err)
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
		signCtx, cancelSign := storageCtx(ctx)
		url, err := s.blobs.PresignDownload(signCtx, photo.Bucket, photo.ObjectKey, s.settings.UploadURLTTL)
		cancelSign()
		if err != nil {
			return nil, fmt.Errorf("sign download for photo %s: %w", photo.ID, err)
		}

		view := PhotoView{
			ID:            photo.ID,
			Status:        photo.Status,
			FailureCode:   photo.FailureCode,
			ObjectKey:     photo.ObjectKey,
			ThumbnailKey:  photo.ThumbnailKey,
			FacesDetected: photo.FacesDetected,
			URL:           url,
			CreatedAt:     photo.CreatedAt,
			UpdatedAt:     photo.UpdatedAt,
		}

		if photo.ThumbnailKey != "" {
			thumbnailCtx, cancelThumbnail := storageCtx(ctx)
			thumbnailURL, err := s.blobs.PresignDownload(thumbnailCtx, photo.Bucket, photo.ThumbnailKey, s.settings.UploadURLTTL)
			cancelThumbnail()
			if err != nil {
				return nil, fmt.Errorf("sign thumbnail download for photo %s: %w", photo.ID, err)
			}
			view.ThumbnailURL = thumbnailURL
		}

		views = append(views, view)
	}

	return views, nil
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

// UploadLimits is what a client may send in one upload, as the service enforces it.
type UploadLimits struct {
	MaxUploadBytes int64 `json:"max_upload_bytes"`
	MaxUploadBatch int   `json:"max_upload_batch"`
}

// Limits reports the limits the upload routes enforce, so a client does not
// carry a copy of them that drifts when the configuration changes.
func (s *EventService) Limits() UploadLimits {
	return UploadLimits{MaxUploadBytes: s.settings.MaxUploadBytes, MaxUploadBatch: s.settings.MaxBatchSize}
}
