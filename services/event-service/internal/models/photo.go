package models

import (
	"time"

	"github.com/google/uuid"
)

// PhotoStatus is the lifecycle of one photo, from the client asking for an
// upload URL to the face-matching result being applied.
//
// There is deliberately no "processing" state. Nothing on this side of the wire
// can observe that a worker has picked a job up — the peer's own database has
// such a row state and its contract explicitly refuses to put it on the wire —
// so a status here that nothing can ever set would be a lie the API tells.
type PhotoStatus string

const (
	// PhotoStatusPending: rows exist and upload URLs were handed out, but the
	// object is not confirmed present yet.
	PhotoStatusPending PhotoStatus = "pending"
	// PhotoStatusUploaded: the object exists and passed the format check, so it
	// is eligible to be queued.
	PhotoStatusUploaded PhotoStatus = "uploaded"
	// PhotoStatusQueued: a job has been published, and this service is waiting
	// for a result.
	PhotoStatusQueued PhotoStatus = "queued"
	// PhotoStatusCompleted: a terminal result arrived and was applied, whether
	// or not it found any faces.
	PhotoStatusCompleted PhotoStatus = "completed"
	// PhotoStatusFailed: terminal. The object reference is kept so the failure
	// can be investigated and, where it is retryable, retried.
	PhotoStatusFailed PhotoStatus = "failed"
)

// CanTransitionTo reports whether the lifecycle may move from s to next.
//
// Every transition lives here rather than at each call site, so "a photo cannot
// go from completed back to queued" is one rule instead of a convention each
// writer has to remember. A transition to the same state is allowed: the
// publisher and the reconciler are both idempotent and re-run on rows that are
// already where they want them.
func (s PhotoStatus) CanTransitionTo(next PhotoStatus) bool {
	if s == next {
		return true
	}

	switch s {
	case PhotoStatusPending:
		return next == PhotoStatusUploaded || next == PhotoStatusFailed
	case PhotoStatusUploaded:
		// Completed as well as queued: the job is published before the status
		// that records it, so a fast peer can answer while the photo still reads
		// `uploaded`. Refusing that would discard the answer permanently.
		return next == PhotoStatusQueued || next == PhotoStatusCompleted || next == PhotoStatusFailed
	case PhotoStatusQueued:
		return next == PhotoStatusCompleted || next == PhotoStatusFailed
	// A failed photo is terminal here. The reconciler sweeps photos that were
	// never queued, not ones that ran and failed: retrying those would need a
	// decision about how many times, which nothing has made.
	default:
		return false
	}
}

// AllStatuses lists every lifecycle state.
//
// It exists so a caller can derive the legal predecessors of a move by asking
// CanTransitionTo rather than restating the transition table in SQL — one rule,
// checked in one place, used by both the in-process guard and the UPDATE's WHERE
// clause.
func AllStatuses() []PhotoStatus {
	return []PhotoStatus{
		PhotoStatusPending,
		PhotoStatusUploaded,
		PhotoStatusQueued,
		PhotoStatusCompleted,
		PhotoStatusFailed,
	}
}

// Photo is one uploaded image and its processing state.
//
// Bucket and ObjectKey are stored rather than derived so the reference survives
// a configuration change and so a failed photo still points at its object.
type Photo struct {
	ID      uuid.UUID `json:"id"       gorm:"type:uuid;primaryKey"`
	EventID uuid.UUID `json:"event_id" gorm:"type:uuid;not null;index;index:idx_photos_event_sha256,unique,priority:1"`
	Event   *Event    `json:"-"        gorm:"foreignKey:EventID;references:ID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`

	// Bucket is a bare bucket name and ObjectKey a bare key — no URL, no scheme.
	// The job contract forbids a location that could carry credentials, and the
	// peer's parser refuses one.
	Bucket    string `json:"-"           gorm:"not null;size:255"`
	ObjectKey string `json:"object_key"  gorm:"not null"`

	// ContentSHA256 is the base64 SHA-256 of the file, kept so a re-upload of
	// the same file to the same event is recognised. Empty on photos that
	// predate it. It is not part of the API: it is a lookup key, not a fact the
	// client needs back. The unique index is partial — a failed photo releases
	// its hash — and priority 2 puts it after event_id.
	ContentSHA256 string `json:"-" gorm:"type:varchar(44);not null;default:'';index:idx_photos_event_sha256,unique,priority:2,where:content_sha256 <> '' AND status <> 'failed'"`

	// ChecksumSigned records that every upload link this row was ever given had
	// ContentSHA256 signed in, so storage has already verified the bytes. Written
	// when the row is created and never after: flipping it later would vouch for
	// an unsigned link that is still valid.
	ChecksumSigned bool `json:"-" gorm:"not null;default:false"`

	// BatchID groups the photos created by one upload request. Nil on photos
	// that predate it.
	BatchID *uuid.UUID `json:"batch_id,omitempty" gorm:"type:uuid"`

	// ThumbnailKey is set when the client uploaded a downscaled copy alongside
	// the original, so a grid view does not download full-size photos.
	ThumbnailKey string `json:"thumbnail_key,omitempty"`

	Status PhotoStatus `json:"status" gorm:"type:varchar(20);not null;default:'pending';check:status IN ('pending','uploaded','queued','completed','failed')"`

	// JobKey is the idempotency key of the job published for this photo, and is
	// what a result is correlated by.
	JobKey string `json:"job_key,omitempty" gorm:"index"`

	// FailureCode is a machine-readable reason, never a human sentence.
	FailureCode string `json:"failure_code,omitempty"`

	// FacesDetected is how many faces the peer's detection stage found. It is
	// recorded because "processed, no faces in it" and "detection found nothing
	// to match" look identical in the face rows, and only this column tells an
	// operator which one they are looking at.
	FacesDetected int `json:"faces_detected" gorm:"not null;default:0"`

	QueuedAt    *time.Time `json:"queued_at,omitempty"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`

	// UpdatedAt is indexed for the reconciler's sweep (`ListStale`), which asks
	// for the photos that have sat in `uploaded` since before a cutoff and takes
	// them oldest first. The index is partial on that one status, so it holds the
	// rows the sweep is looking for — normally none — rather than one entry per
	// photo ever uploaded, and it carries them in the order the sweep wants them.
	// idx_photos_pending_sweep does the same for the sweep of pending photos.
	UpdatedAt time.Time `json:"updated_at" gorm:"index:idx_photos_reconcile_sweep,where:status = 'uploaded';index:idx_photos_pending_sweep,where:status = 'pending'"`
}

func (Photo) TableName() string { return "photos" }
