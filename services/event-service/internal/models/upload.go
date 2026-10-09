package models

// Upload tracks the state of one photo upload for an event.
type Upload struct {
	PhotoName    string `json:"photo_name" gorm:"primaryKey"`
	EventName    string `json:"event_name" gorm:"not null;index"`
	UploadStatus string `json:"upload_status" gorm:"type:varchar(20);not null;default:pending"`
}

func (Upload) TableName() string { return "uploads" }
