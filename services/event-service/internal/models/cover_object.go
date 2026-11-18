package models

import (
	"time"

	"github.com/google/uuid"
)

// CoverObject is a cover object no event is serving: an upload not yet confirmed,
// whose id is the upload id, or a rejected or replaced cover waiting to be removed.
//
// There is deliberately no foreign key to events. A row has to outlive its event,
// because a link signed before the delete can still land an object afterwards.
type CoverObject struct {
	ID        uuid.UUID `gorm:"type:uuid;primaryKey"`
	EventID   uuid.UUID `gorm:"type:uuid;not null"`
	Bucket    string    `gorm:"type:text;not null"`
	ObjectKey string    `gorm:"type:text;not null"`
	// DeleteAfter is when the sweep may remove the object, by the database clock.
	DeleteAfter time.Time `gorm:"type:timestamptz;not null;index:idx_cover_objects_delete_after"`
	// RetryAfter holds a failed delete back from the sweep until then.
	RetryAfter *time.Time `gorm:"type:timestamptz"`
	CreatedAt  time.Time  `gorm:"type:timestamptz;not null;default:now()"`
}

func (CoverObject) TableName() string { return "cover_objects" }
