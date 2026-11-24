package interfaces

import (
	"context"
	"crypto/rsa"
	"errors"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
)

// The repositories' sentinel errors live here rather than beside the
// implementations, so a caller can recognise a failure without importing the
// storage layer. A service that has to name the concrete package to ask "was
// this not found?" is depending on something it should not know exists.
var (
	// ErrEventNotFound reports that no event has the requested id.
	ErrEventNotFound = errors.New("event not found")
	// ErrPhotoNotFound reports that no photo with that id exists.
	ErrPhotoNotFound = errors.New("photo not found")
	// ErrCoverUploadNotFound reports that this event has no unexpired cover upload
	// with that id.
	ErrCoverUploadNotFound = errors.New("cover upload not found")
	// ErrObjectNotFound reports that an object is not in storage. It is a fact
	// about the request rather than about the store — the client confirmed an
	// upload that never landed — so a caller answers it as a client error.
	ErrObjectNotFound = errors.New("object not found")
	// ErrIllegalTransition reports a lifecycle move the state machine refuses,
	// or one that lost a race with another writer. It is a conflict rather than
	// a bad request: the request itself was well formed, and what refused it was
	// the row having already moved on.
	ErrIllegalTransition = errors.New("illegal photo status transition")
)

// ObjectRef names one stored object: the bucket it lives in and its key there.
//
// The two travel together because the bucket is a property of the object, not of
// the process — a photo records the bucket it was stored against, and the job
// tells the peer to fetch from that one. Reaching for the configured bucket
// instead would delete from wherever configuration points today, which is a
// different place the moment it changes.
type ObjectRef struct {
	Bucket string
	Key    string
}

// EventRepository is the event catalogue contract used by the handlers.
//
// Three of its reads take a visibleTo: the user whose eyes the answer is for,
// or nil for a caller who is shown everything. Nil is the spelling of "no
// filter" — the same one PhotoRepository.ListByEvent uses — so a caller reading
// either interface meets one convention rather than two.
type EventRepository interface {
	Create(ctx context.Context, event *models.Event) error

	// FindByID returns one event. A non-nil visibleTo narrows it to an event the
	// named user appears in, and answers ErrEventNotFound for any other — the
	// same answer as an event that does not exist, so the two cannot be told
	// apart from outside.
	FindByID(ctx context.Context, id uuid.UUID, visibleTo *uuid.UUID) (*models.Event, error)

	// List returns events newest first. The limit is required rather than
	// optional so an unbounded table scan cannot be requested by leaving a
	// parameter out. A non-nil visibleTo narrows the page to the events the
	// named user appears in. A non-empty query narrows it further to events
	// whose name contains it, ignoring case; the text is matched literally, so
	// `%` and `_` in it are not wildcards.
	List(ctx context.Context, query string, limit, offset int, visibleTo *uuid.UUID) ([]models.Event, error)

	// Count takes the same filters as List, so the total and the page can never
	// disagree about what is being counted.
	Count(ctx context.Context, query string, visibleTo *uuid.UUID) (int64, error)

	// Exists reports whether an event with this id is there, reading nothing
	// else about it.
	//
	// It is deliberately not FindByID with the result thrown away. That one
	// computes photo_count in the same statement — a count over the event's
	// uploaded, queued and completed photos — so asking it "does this exist?" costs one aggregate per
	// photo, on the paths that only need to know the row is there.
	Exists(ctx context.Context, id uuid.UUID) (bool, error)

	// Delete removes the event and returns the cover it held at that moment, which
	// an earlier read could not promise: a completion can commit between the two.
	// That cover also gets a cleanup row due after retention, because its upload
	// link can write the object again until then.
	Delete(ctx context.Context, id uuid.UUID, retention time.Duration) (ObjectRef, error)

	// CreateCoverUpload records a pending upload that falls due ttl from now by the
	// database clock.
	CreateCoverUpload(ctx context.Context, upload models.CoverObject, ttl time.Duration) error
	// FindCoverUpload returns this event's unexpired upload, or
	// ErrCoverUploadNotFound.
	FindCoverUpload(ctx context.Context, eventID, uploadID uuid.UUID) (*models.CoverObject, error)
	// RefuseCoverUpload stops this event's upload from ever being confirmed. Its row
	// keeps its deadline, because the upload's link can still write the object.
	RefuseCoverUpload(ctx context.Context, eventID, uploadID uuid.UUID) error
	// PromoteCover makes the upload the event's cover and schedules the previous
	// cover for deletion after retention, in one transaction. Promoting the live
	// cover again is a no-op. It answers ErrEventNotFound, or ErrCoverUploadNotFound
	// for an upload that is gone or expired.
	PromoteCover(ctx context.Context, eventID, uploadID uuid.UUID, retention time.Duration) error
	// ListDueCoverObjects returns up to limit rows the sweep may act on: those past
	// delete_after and not held back by a failed delete. A retried row queues by its
	// retry time, so failures cannot keep newer rows from being reached.
	ListDueCoverObjects(ctx context.Context, limit int) ([]models.CoverObject, error)
	// DeferCoverObject holds a row back from the sweep for delay. delete_after is
	// left alone.
	DeferCoverObject(ctx context.Context, id uuid.UUID, delay time.Duration) error
	// CheckDueCoverObject waits for any promotion holding the row, then reports
	// whether the row is still due and whether its key is some event's live cover.
	// A row found due stays due, so it can no longer be promoted.
	CheckDueCoverObject(ctx context.Context, id uuid.UUID) (due, live bool, err error)
	// DeleteCoverObject removes the row, and is a no-op for one already gone.
	DeleteCoverObject(ctx context.Context, id uuid.UUID) error

	// ListObjectKeys returns every object an event owns, so storage can be
	// cleaned up after the rows are gone.
	ListObjectKeys(ctx context.Context, id uuid.UUID) ([]ObjectRef, error)
}

// PhotoRepository is the lifecycle contract for photos.
type PhotoRepository interface {
	CreateBatch(ctx context.Context, photos []models.Photo) error
	FindByID(ctx context.Context, id uuid.UUID) (*models.Photo, error)
	FindByJobKey(ctx context.Context, jobKey string) (*models.Photo, error)
	// FindByHashes returns the event's photos whose content hash is in hashes.
	// It excludes failed photos, matching the unique index. The order is
	// unspecified, so match results back by hash. Empty input answers nil
	// without a query.
	FindByHashes(ctx context.Context, eventID uuid.UUID, hashes []string) ([]models.Photo, error)

	// ListByEvent narrows to one user's photos when userID is set.
	ListByEvent(ctx context.Context, eventID uuid.UUID, userID *uuid.UUID, limit, offset int) ([]models.Photo, error)
	// ListChangedSince backs the client's progress polling. The cursor is a
	// (since, after) pair, because a batch shares one timestamp.
	ListChangedSince(ctx context.Context, eventID uuid.UUID, since time.Time, after uuid.UUID, limit int) ([]models.Photo, error)
	// ListStale is the reconciler's work queue.
	ListStale(ctx context.Context, statuses []models.PhotoStatus, cutoff time.Time, limit int) ([]models.Photo, error)
	// CountByEvent counts an event's photos, narrowed to one user's when userID
	// is set — so the total describes what is being paged rather than the whole
	// event. It takes the same filter as the listing that called it, and the two
	// have to agree: a total over the whole event beside a page of one leaves a
	// client walking pages that never fill.
	//
	// The filter is not always the client's idea of one. An ordinary user is
	// scoped to their own photos whether or not they asked, so a narrow total is
	// the correct answer for them and not a response to `mine`.
	CountByEvent(ctx context.Context, eventID uuid.UUID, userID *uuid.UUID) (int64, error)

	MarkUploaded(ctx context.Context, id uuid.UUID) error
	// SetThumbnail records the key of a photo's downscaled copy.
	SetThumbnail(ctx context.Context, id uuid.UUID, key string) error
	MarkQueued(ctx context.Context, id uuid.UUID) error
	MarkCompleted(ctx context.Context, id uuid.UUID, facesDetected int) error
	MarkFailed(ctx context.Context, id uuid.UUID, code string) error
	// FailPending fails a photo only while it is still pending and reports
	// whether it did. A rejection claims the row with it before deleting
	// objects, so a peer's confirmation that got there first keeps its objects.
	FailPending(ctx context.Context, id uuid.UUID, code string) (bool, error)
	// TouchPending moves updated_at to now while the photo is still pending, so a
	// relinked upload restarts the abandoned-upload clock, and reports whether it
	// did. False means the row left pending, typically to the sweep's claim.
	TouchPending(ctx context.Context, id uuid.UUID) (bool, error)
	// FailStalePending is FailPending that also refuses a row touched at or after
	// cutoff, so a relink that landed after the sweep listed the row wins.
	FailStalePending(ctx context.Context, id uuid.UUID, cutoff time.Time, code string) (bool, error)
}

// PhotoFaceRepository stores the matches a photo holds, from the two paths that
// find them: the forward result and the retroactive scan.
type PhotoFaceRepository interface {
	// ReplaceMatches makes a photo's matches exactly the ones a result
	// reported, except the rows another path wrote. It owns the rows it wrote,
	// and it may delete only those.
	ReplaceMatches(ctx context.Context, photoID, eventID uuid.UUID, matches []models.Match) error

	// AddMatch records one match without touching the photo's others. It is the
	// additive write a presence needs: a user who registered after the photo was
	// processed is one match, and the result for that photo was produced before
	// they existed as one.
	AddMatch(ctx context.Context, photoID, eventID uuid.UUID, match models.Match) error
}

// ProcessedResultRepository is the at-least-once delivery ledger. Record reports
// whether an incoming result is newer than what has already been applied.
type ProcessedResultRepository interface {
	Record(ctx context.Context, jobKey string, photoID uuid.UUID, processedAt time.Time) (bool, error)
	// MarkApplied records that the outcome behind a claim reached the database.
	MarkApplied(ctx context.Context, jobKey string) error
}

// JobPublisher enqueues one photo-processing job.
//
// It takes the contract's own message rather than a photo, so the layer that
// knows what a job is decides its contents and the transport only carries it.
type JobPublisher interface {
	PublishJob(ctx context.Context, job contract.Job) error
}

// KeyStore supplies the public key that verifies a token's signature.
type KeyStore interface {
	PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error)
}

// ErrKeyNotFound reports that no cached key matches a token's kid.
//
// It is a fact about the token, not about the store, which is why middleware
// answers 401 for it and 503 for every other KeyStore error: a client that
// re-authenticates because the key store is down would be re-authenticating
// against a broken dependency.
var ErrKeyNotFound = errors.New("no matching key")

// PresignedUpload is what a client needs to upload an object itself, without
// the bytes ever passing through this service.
type PresignedUpload struct {
	URL string `json:"url"`
	// Method is what the client must use. It is PUT rather than POST because
	// Backblaze B2's S3-compatible API lists browser uploads to a presigned POST
	// as unsupported, and B2 is where this runs in production.
	Method string `json:"method"`
	// Headers must be sent verbatim: they are part of the signature, so dropping
	// or altering one makes the upload fail rather than silently weaken it.
	Headers map[string]string `json:"headers"`
}

// Blobs is the object-storage surface the service uses.
//
// Every method takes a bucket and a bare object key, never a URL — and the
// bucket is the photo's own stored reference rather than a second reading of the
// configuration, so the place this service writes, reads and deletes is always
// the place the job told the peer to fetch from.
type Blobs interface {
	// PresignUpload returns a presigned PUT that accepts exactly contentLength
	// bytes.
	//
	// The length is signed into the request, which is what makes the storage
	// service itself refuse a body of any other size — a presigned PUT carries no
	// policy document, so this is the only bound that applies before the bytes
	// land. It is why a caller has to know each upload's size up front.
	//
	// A non-empty checksumSHA256, the standard base64 of the body's SHA-256, is
	// signed in as well, so the storage service refuses any other bytes at the PUT.
	// Empty means no checksum.
	PresignUpload(ctx context.Context, bucket, objectKey string, contentLength int64, checksumSHA256 string) (*PresignedUpload, error)
	// PresignDownload returns a short-lived GET URL for a private object.
	PresignDownload(ctx context.Context, bucket, objectKey string, ttl time.Duration) (string, error)
	// Stat returns an object's size without reading it.
	Stat(ctx context.Context, bucket, objectKey string) (int64, error)
	// ReadPrefix returns at most n leading bytes, so a format check does not
	// pay for the whole photo.
	ReadPrefix(ctx context.Context, bucket, objectKey string, n int) ([]byte, error)
	// SHA256 streams the whole object through a hash and returns the standard
	// base64 digest, the form a client declares. It reads every byte, so a caller
	// runs it after the checks that are cheaper.
	SHA256(ctx context.Context, bucket, objectKey string) (string, error)
	// Delete removes an object, and DeleteMany removes a batch of them in one
	// request per thousand rather than one per object.
	Delete(ctx context.Context, bucket, objectKey string) error
	DeleteMany(ctx context.Context, bucket string, objectKeys []string) error
}
