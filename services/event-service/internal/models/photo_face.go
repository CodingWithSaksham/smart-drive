package models

import (
	"time"

	"github.com/google/uuid"
)

// PhotoFace is one face in one photo matched to one registered user.
//
// A photo has zero, one or many of these: an event photo can contain several
// faces, and a face that matched nobody produces no row at all rather than a
// row with an invented user. A zero-row photo is still a completed photo.
//
// UpdatedAt is the match time: a reprocessed result rewrites the row through an
// upsert, so UpdatedAt moves with the distance it corrects. That is the
// "matched_at" of the design, and it is why no separate column exists for it.
type PhotoFace struct {
	ID      uuid.UUID `json:"id"       gorm:"type:uuid;primaryKey"`
	PhotoID uuid.UUID `json:"photo_id" gorm:"type:uuid;not null;uniqueIndex:idx_photo_face_user"`
	// EventID is denormalised from the photo so the "every photo of this event
	// that shows this user" query does not need the join.
	EventID uuid.UUID `json:"event_id" gorm:"type:uuid;not null;index"`
	UserID  uuid.UUID `json:"user_id"  gorm:"type:uuid;not null;uniqueIndex:idx_photo_face_user;index"`

	// Distance is the cosine distance between the detected face and the
	// registered user: lower is better, 0 is identical. It is deliberately not
	// named confidence — the two rank in opposite directions, and the contract's
	// parser refuses a field by that name for exactly that reason.
	Distance float64 `json:"distance" gorm:"not null"`

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func (PhotoFace) TableName() string { return "photo_faces" }

// Match is one user a result reported in one photo.
//
// It lives here rather than beside the repository so the repository interface
// can name it without the handlers' contract depending on the storage layer.
type Match struct {
	UserID   uuid.UUID
	Distance float64
}
