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
	Event      *Event     `json:"-" gorm:"foreignKey:EventName;references:EventName;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
	Upload     *Upload    `json:"-" gorm:"foreignKey:PhotoName;references:PhotoName;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
}

func (PhotoFace) TableName() string { return "photo_faces" }
