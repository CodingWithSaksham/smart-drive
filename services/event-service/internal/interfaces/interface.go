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

// EventRepository is the event catalogue contract used by the handlers.
type EventRepository interface {
	Create(ctx context.Context, event *models.Event) error
	FindByID(ctx context.Context, id uuid.UUID) (*models.Event, error)
	List(ctx context.Context, limit, offset int) ([]models.Event, error)
	Count(ctx context.Context) (int64, error)
	Delete(ctx context.Context, id uuid.UUID) error

	// OwnsEvent reports whether userID created the event. It is the whole of
	// the write authorization: any authenticated caller may read an event, and
	// only its owner may change it.
	OwnsEvent(ctx context.Context, id, userID uuid.UUID) (bool, error)

	// ListObjectKeys returns every object key in an event, so storage can be
	// cleaned up after the rows are gone.
	ListObjectKeys(ctx context.Context, id uuid.UUID) ([]string, error)
}

// PhotoRepository is the lifecycle contract for photos.
type PhotoRepository interface {
	CreateBatch(ctx context.Context, photos []models.Photo) error
	FindByID(ctx context.Context, id uuid.UUID) (*models.Photo, error)
	FindByJobKey(ctx context.Context, jobKey string) (*models.Photo, error)

	// ListByEvent narrows to one user's photos when userID is set.
	ListByEvent(ctx context.Context, eventID uuid.UUID, userID *uuid.UUID, limit, offset int) ([]models.Photo, error)
	// ListChangedSince backs the client's progress polling.
	ListChangedSince(ctx context.Context, eventID uuid.UUID, since time.Time, limit int) ([]models.Photo, error)
	// ListStale is the reconciler's work queue.
	ListStale(ctx context.Context, statuses []models.PhotoStatus, cutoff time.Time, limit int) ([]models.Photo, error)
	// CountByEvent counts an event's photos, narrowed to one user's when userID
	// is set — so a client paging `mine` gets a total for what it is paging
	// rather than for the whole event.
	CountByEvent(ctx context.Context, eventID uuid.UUID, userID *uuid.UUID) (int64, error)

	MarkUploaded(ctx context.Context, id uuid.UUID) error
	MarkQueued(ctx context.Context, id uuid.UUID, jobKey string) error
	MarkCompleted(ctx context.Context, id uuid.UUID, facesDetected int) error
	MarkFailed(ctx context.Context, id uuid.UUID, code string) error
}

// PhotoFaceRepository stores the matches a result reported.
type PhotoFaceRepository interface {
	ReplaceMatches(ctx context.Context, photoID, eventID uuid.UUID, matches []models.Match) error
	ListByPhoto(ctx context.Context, photoID uuid.UUID) ([]models.PhotoFace, error)
}

// ProcessedResultRepository is the at-least-once delivery ledger. Record reports
// whether an incoming result is newer than what has already been applied.
type ProcessedResultRepository interface {
	Record(ctx context.Context, jobKey string, photoID uuid.UUID, processedAt time.Time) (bool, error)
	// Latest returns when the peer processed the newest result already applied
	// for a job key. ok is false when none has been.
	//
	// It is a read rather than a fold into Record because the caller has to
	// decide *before* writing anything: a stale replay must not reach the
	// database at all, and a write that only reports "not newer" afterwards has
	// already done the damage it was meant to prevent.
	Latest(ctx context.Context, jobKey string) (processedAt time.Time, ok bool, err error)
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
// Every method takes a bare object key: the bucket is configuration, and the
// contract's rule that a location must not be expressible as a URL starts here.
type Blobs interface {
	// PresignUpload returns a presigned PUT that accepts exactly contentLength
	// bytes.
	//
	// The length is signed into the request, which is what makes the storage
	// service itself refuse a body of any other size — a presigned PUT carries no
	// policy document, so this is the only bound that applies before the bytes
	// land. It is why a caller has to know each upload's size up front.
	PresignUpload(ctx context.Context, objectKey string, contentLength int64) (*PresignedUpload, error)
	// PresignDownload returns a short-lived GET URL for a private object.
	PresignDownload(ctx context.Context, objectKey string, ttl time.Duration) (string, error)
	// Stat returns an object's size without reading it.
	Stat(ctx context.Context, objectKey string) (int64, error)
	// ReadPrefix returns at most n leading bytes, so a format check does not
	// pay for the whole photo.
	ReadPrefix(ctx context.Context, objectKey string, n int) ([]byte, error)
	// Delete removes an object.
	Delete(ctx context.Context, objectKey string) error
	// AllowedBucket reports whether a bucket named in a message may be read.
	AllowedBucket(bucket string) bool
}
