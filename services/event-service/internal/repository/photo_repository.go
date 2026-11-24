package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type PhotoRepository struct{ db *gorm.DB }

func NewPhotoRepository(db *gorm.DB) *PhotoRepository { return &PhotoRepository{db: db} }

// CreateBatch inserts one upload batch in a single statement. The batch is all
// or nothing: a half-created batch would hand the client URLs for rows that do
// not exist, so nothing could ever confirm them.
func (r *PhotoRepository) CreateBatch(ctx context.Context, photos []models.Photo) error {
	if len(photos) == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Create(&photos).Error
}

func (r *PhotoRepository) FindByID(ctx context.Context, id uuid.UUID) (*models.Photo, error) {
	var photo models.Photo
	err := r.db.WithContext(ctx).First(&photo, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, interfaces.ErrPhotoNotFound
	}
	if err != nil {
		return nil, err
	}
	return &photo, nil
}

// FindByJobKey resolves the photo a result message is about. It is a lookup by
// the idempotency key, which is the only identifier a result and a job share.
func (r *PhotoRepository) FindByJobKey(ctx context.Context, jobKey string) (*models.Photo, error) {
	var photo models.Photo
	err := r.db.WithContext(ctx).First(&photo, "job_key = ?", jobKey).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, interfaces.ErrPhotoNotFound
	}
	if err != nil {
		return nil, err
	}
	return &photo, nil
}

// FindByHashes returns the event's photos that already hold one of the hashes.
// Failed photos are left out to match the unique index, which lets a failed
// photo's hash be uploaded again.
func (r *PhotoRepository) FindByHashes(ctx context.Context, eventID uuid.UUID, hashes []string) ([]models.Photo, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	var photos []models.Photo
	err := r.db.WithContext(ctx).
		Where("event_id = ? AND content_sha256 IN ? AND status <> ?", eventID, hashes, models.PhotoStatusFailed).
		Find(&photos).Error
	return photos, err
}

// ListByEvent returns an event's photos.
//
// When userID is set the result narrows to the photos that user appears in,
// which is how a viewer sees their own photos and nothing about anyone else's.
// The join cannot duplicate a photo: a face row is unique per (photo, user).
func (r *PhotoRepository) ListByEvent(ctx context.Context, eventID uuid.UUID, userID *uuid.UUID, limit, offset int) ([]models.Photo, error) {
	photos := make([]models.Photo, 0, limit)

	query := r.db.WithContext(ctx).Model(&models.Photo{}).Where("photos.event_id = ?", eventID)
	if userID != nil {
		query = query.
			Joins("JOIN photo_faces ON photo_faces.photo_id = photos.id").
			Where("photo_faces.user_id = ?", *userID)
	}

	err := query.
		Order("photos.created_at, photos.id").
		Limit(limit).
		Offset(offset).
		Find(&photos).Error
	return photos, err
}

// CountByEvent counts the photos a listing would page through. It takes the same
// filter as ListByEvent so the total and the page can never disagree about what
// is being counted.
func (r *PhotoRepository) CountByEvent(ctx context.Context, eventID uuid.UUID, userID *uuid.UUID) (int64, error) {
	var total int64

	query := r.db.WithContext(ctx).Model(&models.Photo{}).Where("photos.event_id = ?", eventID)
	if userID != nil {
		query = query.
			Joins("JOIN photo_faces ON photo_faces.photo_id = photos.id").
			Where("photo_faces.user_id = ?", *userID)
	}

	err := query.Count(&total).Error
	return total, err
}

// ListChangedSince returns the photos whose row changed after a cursor, which
// is what the client polls while an upload is in flight so it can advance a
// progress indicator without refetching the whole event.
//
// The cursor is a pair, not a timestamp, and it has to be: a batch is inserted
// in one statement, and GORM stamps every row of it with a single timestamp.
// Ordered and filtered on the time alone, a batch larger than one page is
// permanently half-visible — the client advances to the batch's timestamp, and
// the rows after the first page never satisfy "greater than" it again.
//
// A nil `after` is the first poll: it is the lowest UUID, so the comparison is
// simply "at or after `since`".
func (r *PhotoRepository) ListChangedSince(ctx context.Context, eventID uuid.UUID, since time.Time, after uuid.UUID, limit int) ([]models.Photo, error) {
	photos := make([]models.Photo, 0, limit)
	err := r.db.WithContext(ctx).
		Where("event_id = ? AND (updated_at, id) > (?, ?)", eventID, since, after).
		Order("updated_at, id").
		Limit(limit).
		Find(&photos).Error
	return photos, err
}

// ListStale returns the reconciler's work queue: rows that have sat in one of
// the given states since before cutoff.
func (r *PhotoRepository) ListStale(ctx context.Context, statuses []models.PhotoStatus, cutoff time.Time, limit int) ([]models.Photo, error) {
	photos := make([]models.Photo, 0, limit)
	err := r.db.WithContext(ctx).
		Where("status IN ?", statuses).
		Where("updated_at < ?", cutoff).
		Order("updated_at").
		Limit(limit).
		Find(&photos).Error
	return photos, err
}

/*
MarkUploaded records that the object is present and passed the format check.
*/
func (r *PhotoRepository) MarkUploaded(ctx context.Context, id uuid.UUID) error {
	return r.mark(ctx, id, models.PhotoStatusUploaded, nil)
}

/*
SetThumbnail records where a photo's downscaled copy was stored.

It is separate from MarkUploaded because the two are independent: a thumbnail can
arrive late, or not at all, and neither outcome should move the photo's status.
*/
func (r *PhotoRepository) SetThumbnail(ctx context.Context, id uuid.UUID, key string) error {
	return r.db.WithContext(ctx).
		Model(&models.Photo{}).
		Where("id = ?", id).
		Update("thumbnail_key", key).Error
}

/*
MarkQueued records that a job was published.

It does not write job_key: the key is derived from the photo's own ids and is set
when the row is created, so a result that overtakes the publish can still find
the row it belongs to.
*/
func (r *PhotoRepository) MarkQueued(ctx context.Context, id uuid.UUID) error {
	return r.mark(ctx, id, models.PhotoStatusQueued, map[string]any{
		"queued_at":    time.Now(),
		"failure_code": "",
	})
}

/*
MarkCompleted records a terminal result that found whatever it found.
*/
func (r *PhotoRepository) MarkCompleted(ctx context.Context, id uuid.UUID, facesDetected int) error {
	return r.mark(ctx, id, models.PhotoStatusCompleted, map[string]any{
		"completed_at":   time.Now(),
		"faces_detected": facesDetected,
		"failure_code":   "",
	})
}

/*
MarkFailed records a terminal failure, keeping the object reference intact.
*/
func (r *PhotoRepository) MarkFailed(ctx context.Context, id uuid.UUID, code string) error {
	return r.mark(ctx, id, models.PhotoStatusFailed, map[string]any{
		"completed_at": time.Now(),
		"failure_code": code,
	})
}

/*
FailPending is MarkFailed for a rejection: it only fails a row that is still
pending, and reports whether it did.

The caller deletes the row's objects when this returns true. A row that has
moved on means a concurrent confirmation verified those objects, so the guard
is what keeps a stale rejection from deleting them.
*/
func (r *PhotoRepository) FailPending(ctx context.Context, id uuid.UUID, code string) (bool, error) {
	result := r.db.WithContext(ctx).
		Model(&models.Photo{}).
		Where("id = ? AND status = ?", id, models.PhotoStatusPending).
		Updates(map[string]any{
			"status":       models.PhotoStatusFailed,
			"completed_at": time.Now(),
			"failure_code": code,
		})
	return result.RowsAffected > 0, result.Error
}

// TouchPending restarts the abandoned-upload clock of a photo still pending.
func (r *PhotoRepository) TouchPending(ctx context.Context, id uuid.UUID) (bool, error) {
	result := r.db.WithContext(ctx).
		Model(&models.Photo{}).
		Where("id = ? AND status = ?", id, models.PhotoStatusPending).
		Update("updated_at", time.Now())
	return result.RowsAffected > 0, result.Error
}

// FailStalePending claims an abandoned upload for the sweep. The updated_at guard
// is in the UPDATE so a relink between the listing and the claim keeps its row.
func (r *PhotoRepository) FailStalePending(ctx context.Context, id uuid.UUID, cutoff time.Time, code string) (bool, error) {
	result := r.db.WithContext(ctx).
		Model(&models.Photo{}).
		Where("id = ? AND status = ? AND updated_at < ?", id, models.PhotoStatusPending, cutoff).
		Updates(map[string]any{
			"status":       models.PhotoStatusFailed,
			"completed_at": time.Now(),
			"failure_code": code,
		})
	return result.RowsAffected > 0, result.Error
}

// mark moves a photo to `to`, refusing unless the row is in one of the states
// the transition table allows it to come from.
//
// The guard is in the UPDATE rather than in a read-then-write: two writers that
// both read `queued` would otherwise both be allowed to write, and the second
// would silently undo the first. Here the WHERE matches nothing and the caller
// is told, so an illegal move is impossible rather than merely discouraged.
func (r *PhotoRepository) mark(ctx context.Context, id uuid.UUID, to models.PhotoStatus, changes map[string]any) error {
	if changes == nil {
		changes = map[string]any{}
	}
	changes["status"] = to

	result := r.db.WithContext(ctx).
		Model(&models.Photo{}).
		Where("id = ?", id).
		Where("status IN ?", allowedPredecessors(to)).
		Updates(changes)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		// Nothing matched, which is either a missing row or an illegal move.
		// Reading it back separates the two, and the read is only paid on the
		// path that already failed.
		if _, err := r.FindByID(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("%w: to %s", interfaces.ErrIllegalTransition, to)
	}
	return nil
}

// allowedPredecessors derives the states a move to `to` is legal from, by asking
// the model rather than restating the table.
func allowedPredecessors(to models.PhotoStatus) []models.PhotoStatus {
	all := models.AllStatuses()
	allowed := make([]models.PhotoStatus, 0, len(all))
	for _, from := range all {
		if from.CanTransitionTo(to) {
			allowed = append(allowed, from)
		}
	}
	return allowed
}
