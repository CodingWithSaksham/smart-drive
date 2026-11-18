package repository

import (
	"context"
	"errors"
	"strings"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type EventRepository struct{ db *gorm.DB }

func NewEventRepository(db *gorm.DB) *EventRepository { return &EventRepository{db: db} }

// photoCountSelect computes photo_count in the same statement as the row, so the
// number the API reports is the number of photos that exist at that moment.
//
// It counts every photo of the event, not the ones the caller may see, and that
// is deliberate: photo_count is a property of the event, like its name, and a
// number that changed with who was asking would make the same event describe
// itself two ways.
const photoCountSelect = "events.*, (SELECT count(*) FROM photos WHERE photos.event_id = events.id) AS photo_count"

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

// Delete removes the event. Photos and their face rows go with it through the
// ON DELETE CASCADE declared on the association; the objects in storage do not,
// and are removed by the cleanup the caller schedules.
func (r *EventRepository) Delete(ctx context.Context, id uuid.UUID) error {
	result := r.db.WithContext(ctx).Delete(&models.Event{}, "id = ?", id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return interfaces.ErrEventNotFound
	}
	return nil
}

// UpdateCover records where the event's cover is stored; empty strings clear it.
//
// A map rather than a struct, because Updates skips a struct's zero values and
// clearing would otherwise write nothing.
func (r *EventRepository) UpdateCover(ctx context.Context, id uuid.UUID, bucket, key string) error {
	result := r.db.WithContext(ctx).
		Model(&models.Event{}).
		Where("id = ?", id).
		Updates(map[string]any{"cover_bucket": bucket, "cover_key": key})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return interfaces.ErrEventNotFound
	}
	return nil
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
