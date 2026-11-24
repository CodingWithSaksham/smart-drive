package models

import (
	"time"

	"github.com/google/uuid"
)

// Event is an album an administrator created and uploaded photos into.
//
// Name is the human-readable handle and stays unique; ID is what everything
// else references, because the job contract addresses events by UUID.
type Event struct {
	ID uuid.UUID `json:"id"      gorm:"type:uuid;primaryKey"`
	// OwnerID is the administrator who created the event.
	//
	// It records who, and no longer decides anything. Any administrator may add
	// to or manage any event, and an ordinary user may not write at all — so
	// nothing reads this column to answer "may they?". What a caller may READ is
	// a different question again, and is answered by the photo_faces rows that
	// place them in an event rather than by this one.
	OwnerID uuid.UUID `json:"owner_id" gorm:"type:uuid;not null;index"`
	Name    string    `json:"name"     gorm:"uniqueIndex;not null;size:200"`

	// PhotoCount is computed by the query, not stored. A denormalised counter
	// has to be kept true by every writer — including the ones that fail, the
	// cascade deletes and the retries — and a counter that drifts is worse than
	// no counter, because the API reports a smaller number with full confidence.
	//
	// The tag is `->`, not `-`. Both look like "not a column", but `-` drops the
	// field from the schema altogether, so GORM has nothing to scan the selected
	// alias into and every event reports zero. `->` means read-only: the field is
	// written by no INSERT or UPDATE, and a selected column still lands in it.
	//
	// `-:migration` is the other half, and it is not decoration. Read-only still
	// creates a real column, which stays NULL forever — and then `events.*` in
	// the counting query returns that column alongside the subquery's alias,
	// leaving the reported number up to which of two identically named columns
	// GORM happens to scan last.
	PhotoCount int `json:"photo_count" gorm:"->;-:migration"`

	// CoverBucket and CoverKey locate the confirmed cover image; empty means the
	// event has none. Clearing them needs a map update, because GORM skips zero
	// values in a struct.
	CoverBucket string `json:"-" gorm:"type:text;not null;default:''"`
	CoverKey    string `json:"-" gorm:"type:text;not null;default:'';index:idx_events_cover_key,where:cover_key <> ''"`
	// CoverURL is signed per response and never stored. The tag is `-`, not the
	// `->` PhotoCount needs, because no query selects a value into it.
	CoverURL string `json:"cover_url,omitempty" gorm:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (Event) TableName() string { return "events" }
