package models

import "time"

// PhotoFace records a face detected in an uploaded photo and its match.
type PhotoFace struct {
	ID         uint       `json:"id" gorm:"primaryKey"`
	PhotoName  string     `json:"photo_name" gorm:"not null;index"`
	UserID     string     `json:"user_id" gorm:"not null;index"`
	EventName  string     `json:"event_name" gorm:"not null;index"`
	Confidence float64    `json:"confidence" gorm:"not null"`
	MatchedAt  *time.Time `json:"matched_at,omitempty"`
}

func (PhotoFace) TableName() string { return "photo_faces" }
