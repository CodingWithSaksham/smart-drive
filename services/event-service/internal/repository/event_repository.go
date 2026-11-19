package repository

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type EventRepository struct{ db *gorm.DB }

func NewEventRepository(db *gorm.DB) *EventRepository { return &EventRepository{db: db} }

// photoCountSelect computes photo_count in the same statement as the row, so the
// number the API reports is the number of photos the event holds at that moment:
// ones whose file arrived. A pending photo may never be uploaded and a failed one
// never will be, so neither counts.
//
// It counts the event's uploaded, queued and completed photos whoever is asking,
// not just the ones the caller may see, and that is deliberate: photo_count is a
// property of the event, like its name, and a number that changed with who was
// asking would make the same event describe itself two ways.
const photoCountSelect = "events.*, (SELECT count(*) FROM photos WHERE photos.event_id = events.id AND photos.status IN ('uploaded','queued','completed')) AS photo_count"

// visibleToClause narrows a query over events to those the named user appears in
// — that is, ones holding a photo their face was matched in.
//
// EXISTS rather than a join, because the question is about the event and not
// about the photos: joining photo_faces multiplies each event row by its
// matching photos, which needs a DISTINCT to undo, costs more, and turns a
// paging limit into a limit on rows rather than on events.
const visibleToClause = `EXISTS (
	SELECT 1 FROM photo_faces
	WHERE photo_faces.event_id = events.id AND photo_faces.user_id = ?
)`

// filterVisibleTo applies the clause above, or leaves the query alone for a nil
// user. Nil is what an administrator passes: there is no list of events they may
// not see, so there is nothing to filter by.
func filterVisibleTo(query *gorm.DB, visibleTo *uuid.UUID) *gorm.DB {
	if visibleTo == nil {
		return query
	}
	return query.Where(visibleToClause, *visibleTo)
}

// likeEscaper makes user text literal inside a LIKE pattern; the backslash goes
// first so the escapes it adds are not themselves escaped.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// filterByName keeps the events whose name contains the text, ignoring case. An
// empty text leaves the query alone.
func filterByName(query *gorm.DB, name string) *gorm.DB {
	if name == "" {
		return query
	}
	return query.Where(`events.name ILIKE ? ESCAPE '\'`, "%"+likeEscaper.Replace(name)+"%")
}

func (r *EventRepository) Create(ctx context.Context, event *models.Event) error {
	return r.db.WithContext(ctx).Create(event).Error
}

func (r *EventRepository) FindByID(ctx context.Context, id uuid.UUID, visibleTo *uuid.UUID) (*models.Event, error) {
	var event models.Event
	query := r.db.WithContext(ctx).
		Model(&models.Event{}).
		Select(photoCountSelect).
		Where("events.id = ?", id)

	err := filterVisibleTo(query, visibleTo).First(&event).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// One answer for "no such event" and "not one you appear in". A caller
		// learns nothing about whether the id names an event they were not
		// shown, which is what keeps another person's event unconfirmable.
		return nil, interfaces.ErrEventNotFound
	}
	if err != nil {
		return nil, err
	}
	return &event, nil
}

// Exists answers whether the event is there, and nothing else.
//
// Selects the primary key and stops at the first row, so this is one index probe
// rather than the aggregate photoCountSelect would run — which is the whole
// point of it existing beside FindByID.
func (r *EventRepository) Exists(ctx context.Context, id uuid.UUID) (bool, error) {
	var event models.Event
	err := r.db.WithContext(ctx).
		Model(&models.Event{}).
		Select("id").
		Where("id = ?", id).
		Limit(1).
		Find(&event).Error
	if err != nil {
		return false, err
	}
	// No rows leaves the zero struct rather than raising: Find does not report a
	// missing row the way First does, which is what keeps "absent" out of the
	// error channel and away from everything that treats an error as a fault.
	return event.ID != uuid.Nil, nil
}

// List returns events newest first. The limit is required rather than optional
// so an unbounded table scan cannot be requested by leaving a parameter out.
func (r *EventRepository) List(ctx context.Context, query string, limit, offset int, visibleTo *uuid.UUID) ([]models.Event, error) {
	events := make([]models.Event, 0, limit)
	q := r.db.WithContext(ctx).
		Model(&models.Event{}).
		Select(photoCountSelect)

	err := filterVisibleTo(filterByName(q, query), visibleTo).
		Order("events.created_at DESC, events.id").
		Limit(limit).
		Offset(offset).
		Find(&events).Error
	return events, err
}

func (r *EventRepository) Count(ctx context.Context, query string, visibleTo *uuid.UUID) (int64, error) {
	var total int64
	q := r.db.WithContext(ctx).Model(&models.Event{})
	err := filterVisibleTo(filterByName(q, query), visibleTo).Count(&total).Error
	return total, err
}

// Delete removes the event and returns the cover it held as it went. Photos and
// their face rows go with it through the ON DELETE CASCADE declared on the
// association; the objects in storage do not, and are removed by the cleanup the
// caller schedules. The same statement schedules the cover for the sweep, because
// its upload link can write the object again after that cleanup.
func (r *EventRepository) Delete(ctx context.Context, id uuid.UUID, retention time.Duration) (interfaces.ObjectRef, error) {
	var cover struct {
		CoverBucket string
		CoverKey    string
	}
	result := r.db.WithContext(ctx).
		Raw(`WITH gone AS (
				DELETE FROM events WHERE id = ? RETURNING id, cover_bucket, cover_key
			), scheduled AS (
				INSERT INTO cover_objects (id, event_id, bucket, object_key, delete_after)
				SELECT ?::uuid, id, cover_bucket, cover_key, clock_timestamp() + make_interval(secs => ?)
				FROM gone WHERE cover_key <> ''
			)
			SELECT cover_bucket, cover_key FROM gone`, id, uuid.New(), retention.Seconds()).
		Scan(&cover)
	if result.Error != nil {
		return interfaces.ObjectRef{}, result.Error
	}
	if result.RowsAffected == 0 {
		return interfaces.ObjectRef{}, interfaces.ErrEventNotFound
	}
	return interfaces.ObjectRef{Bucket: cover.CoverBucket, Key: cover.CoverKey}, nil
}

// CreateCoverUpload records a pending upload, due ttl from now by the database's
// clock, which is the clock every later check of the row reads.
func (r *EventRepository) CreateCoverUpload(ctx context.Context, upload models.CoverObject, ttl time.Duration) error {
	return r.db.WithContext(ctx).Exec(
		`INSERT INTO cover_objects (id, event_id, bucket, object_key, delete_after)
		 VALUES (?, ?, ?, ?, now() + make_interval(secs => ?))`,
		upload.ID, upload.EventID, upload.Bucket, upload.ObjectKey, ttl.Seconds(),
	).Error
}

// FindCoverUpload returns this event's upload while it is unexpired.
func (r *EventRepository) FindCoverUpload(ctx context.Context, eventID, uploadID uuid.UUID) (*models.CoverObject, error) {
	var upload models.CoverObject
	err := r.db.WithContext(ctx).
		Where("id = ? AND event_id = ? AND delete_after > now()", uploadID, eventID).
		Take(&upload).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, interfaces.ErrCoverUploadNotFound
	}
	if err != nil {
		return nil, err
	}
	return &upload, nil
}

// RefuseCoverUpload gives the row a new id, which no client holds, so the upload can
// never be confirmed. The row stays until its deadline because the upload's link can
// write the object until then.
func (r *EventRepository) RefuseCoverUpload(ctx context.Context, eventID, uploadID uuid.UUID) error {
	return r.db.WithContext(ctx).Exec(
		"UPDATE cover_objects SET id = ? WHERE id = ? AND event_id = ? AND delete_after > now()",
		uuid.New(), uploadID, eventID,
	).Error
}

// PromoteCover makes the upload the event's cover. The event's row lock orders
// racing completions, so the last to commit wins and each schedules the cover it
// replaced.
//
// Expiry is read from clock_timestamp(), not now(): now() is when this transaction
// began, and it may have waited on the lock past the moment the sweep took the row.
func (r *EventRepository) PromoteCover(ctx context.Context, eventID, uploadID uuid.UUID, retention time.Duration) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var event models.Event
		err := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Select("id", "cover_bucket", "cover_key").
			Where("id = ?", eventID).
			Take(&event).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return interfaces.ErrEventNotFound
		}
		if err != nil {
			return err
		}
		// A concurrent completion of this same upload got here first.
		if event.CoverKey == objectkey.Cover(eventID, uploadID) {
			return nil
		}

		var upload models.CoverObject
		err = tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ? AND event_id = ?", uploadID, eventID).
			Take(&upload).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return interfaces.ErrCoverUploadNotFound
		}
		if err != nil {
			return err
		}
		// Asked separately, once the lock is held: Postgres does not re-check a WHERE
		// after waiting on a lock whose holder wrote nothing, as the sweep's does not.
		var unexpired bool
		err = tx.Raw("SELECT delete_after > clock_timestamp() FROM cover_objects WHERE id = ?", uploadID).
			Scan(&unexpired).Error
		if err != nil {
			return err
		}
		if !unexpired {
			return interfaces.ErrCoverUploadNotFound
		}

		err = tx.Model(&models.Event{}).
			Where("id = ?", eventID).
			Updates(map[string]any{"cover_bucket": upload.Bucket, "cover_key": upload.ObjectKey}).Error
		if err != nil {
			return err
		}
		if err := tx.Delete(&models.CoverObject{}, "id = ?", uploadID).Error; err != nil {
			return err
		}
		if event.CoverKey == "" {
			return nil
		}
		return tx.Exec(
			`INSERT INTO cover_objects (id, event_id, bucket, object_key, delete_after)
			 VALUES (?, ?, ?, ?, clock_timestamp() + make_interval(secs => ?))`,
			uuid.New(), eventID, event.CoverBucket, event.CoverKey, retention.Seconds(),
		).Error
	})
}

// ListDueCoverObjects returns the rows the sweep may act on. A retried row queues by
// its retry time, so rows that keep failing cannot fill every batch.
func (r *EventRepository) ListDueCoverObjects(ctx context.Context, limit int) ([]models.CoverObject, error) {
	due := make([]models.CoverObject, 0, limit)
	err := r.db.WithContext(ctx).
		Where("delete_after <= now() AND (retry_after IS NULL OR retry_after <= now())").
		Order("COALESCE(retry_after, delete_after), id").
		Limit(limit).
		Find(&due).Error
	return due, err
}

// DeferCoverObject holds the row back from the sweep for delay.
func (r *EventRepository) DeferCoverObject(ctx context.Context, id uuid.UUID, delay time.Duration) error {
	return r.db.WithContext(ctx).
		Model(&models.CoverObject{}).
		Where("id = ?", id).
		Update("retry_after", gorm.Expr("now() + make_interval(secs => ?)", delay.Seconds())).Error
}

// CheckDueCoverObject takes the row's lock, so it waits for a promotion that read
// the row before it fell due. Once this answers due, no promotion can pass its own
// expiry check, so the object is safe to delete after the lock is released.
func (r *EventRepository) CheckDueCoverObject(ctx context.Context, id uuid.UUID) (due, live bool, err error) {
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row models.CoverObject
		found := tx.Clauses(clause.Locking{Strength: clause.LockingStrengthUpdate}).
			Where("id = ? AND delete_after <= clock_timestamp()", id).
			Limit(1).
			Find(&row)
		if found.Error != nil || found.RowsAffected == 0 {
			return found.Error
		}
		due = true
		// The redundant <> '' lets even a generic plan use the partial idx_events_cover_key.
		return tx.Raw("SELECT EXISTS (SELECT 1 FROM events WHERE cover_key = ? AND cover_key <> '')", row.ObjectKey).Scan(&live).Error
	})
	return due, live, err
}

// DeleteCoverObject removes the row, and is a no-op for one already gone.
func (r *EventRepository) DeleteCoverObject(ctx context.Context, id uuid.UUID) error {
	return r.db.WithContext(ctx).Delete(&models.CoverObject{}, "id = ?", id).Error
}

// ListObjectKeys returns every object key in the event — each photo's original
// and its thumbnail — so a delete can clean up storage after the rows are gone.
//
// The thumbnails matter as much as the originals and are easier to forget. Their
// key is derived from the two ids rather than recorded, so a client that uploaded
// one and then abandoned the batch leaves an object that no row names: every
// thumbnail's key is therefore returned whether or not the row records it, and
// the recorded one as well when it is something else. Deleting a key that was
// never written is a no-op, and the alternative is bytes that nothing can ever
// name again once the cascade has run.
func (r *EventRepository) ListObjectKeys(ctx context.Context, id uuid.UUID) ([]interfaces.ObjectRef, error) {
	var rows []struct {
		ID           uuid.UUID
		Bucket       string
		ObjectKey    string
		ThumbnailKey string
	}
	err := r.db.WithContext(ctx).
		Model(&models.Photo{}).
		Select("id", "bucket", "object_key", "thumbnail_key").
		Where("event_id = ?", id).
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}

	refs := make([]interfaces.ObjectRef, 0, len(rows)*2)
	for _, row := range rows {
		refs = append(refs, interfaces.ObjectRef{Bucket: row.Bucket, Key: row.ObjectKey})

		derived := objectkey.Thumbnail(id, row.ID)
		if row.ThumbnailKey != "" && row.ThumbnailKey != derived {
			refs = append(refs, interfaces.ObjectRef{Bucket: row.Bucket, Key: row.ThumbnailKey})
		}
		refs = append(refs, interfaces.ObjectRef{Bucket: row.Bucket, Key: derived})
	}
	return refs, nil
}
