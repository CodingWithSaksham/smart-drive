package models

import (
	"time"

	"github.com/google/uuid"
)

// ProcessedResult is the ledger of result messages this service has applied.
//
// SQS delivers at least once, so the same result can arrive twice and results
// can arrive out of order. Recording the job key and when the peer processed it
// is what makes replaying a message a no-op and what stops an older result from
// overwriting a newer one. The key is the whole identity of the row: a result
// carries no id of its own.
type ProcessedResult struct {
	JobKey  string    `json:"job_key"  gorm:"primaryKey"`
	PhotoID uuid.UUID `json:"photo_id" gorm:"type:uuid;not null;index"`

	// ProcessedAt is the peer's clock, taken from the message rather than from
	// this service, so ordering compares like with like.
	ProcessedAt time.Time `json:"processed_at" gorm:"not null"`
	// RecordedAt is when this service applied it, which is the useful column
	// when a message is late and the two disagree.
	RecordedAt time.Time `json:"recorded_at"`

	// AppliedAt is when the outcome reached the database, and it is the whole
	// difference between "this result has been dealt with" and "something
	// claimed it and then died". A null here means a redelivery should try
	// again; without it, a crashed attempt would look like a finished one and
	// the result would be dropped on the floor.
	AppliedAt *time.Time `json:"applied_at,omitempty"`

	// The association is here for the cascade: a ledger row is scoped to the
	// photo it describes, and outliving it would leave rows nothing can reach.
	Photo *Photo `json:"-" gorm:"foreignKey:PhotoID;references:ID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
}

func (ProcessedResult) TableName() string { return "processed_results" }
