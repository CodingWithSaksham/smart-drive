package models

import "time"

type Event struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	CreatedAt     time.Time  `json:"created_at"`
	IndexMode     string     `json:"index_mode"`
	Status        string     `json:"status"`
	TotalImages   int        `json:"total_images"`
	IndexedImages int        `json:"indexed_images"`
	FailedImages  int        `json:"failed_images"`
	StartedAt     *time.Time `json:"started_at,omitempty"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
}
