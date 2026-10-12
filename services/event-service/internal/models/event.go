package models

import (
	"time"

	"github.com/google/uuid"
)

// Event is an album an admin created and uploaded photos into.
//
// Name is the human-readable handle and stays unique; ID is what everything
// else references, because the job contract addresses events by UUID.
type Event struct {
	ID uuid.UUID `json:"id"      gorm:"type:uuid;primaryKey"`
	// OwnerID is the admin who created the event. Anyone authenticated may view
	// an event and its photos; only the owner may add to it or manage it.
	OwnerID uuid.UUID `json:"owner_id" gorm:"type:uuid;not null;index"`
	Name    string    `json:"name"     gorm:"uniqueIndex;not null;size:200"`

	// PhotoCount is computed by the query, not stored. A denormalised counter
	// has to be kept true by every writer — including the ones that fail, the
	// cascade deletes and the retries — and a counter that drifts is worse than
	// no counter, because the API reports a smaller number with full confidence.
	PhotoCount int `json:"photo_count" gorm:"-"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (Event) TableName() string { return "events" }
