package models

type UploadStatus string

const (
	UploadStatusPending  UploadStatus = "pending"
	UploadStatusUploaded UploadStatus = "uploaded"
	UploadStatusFailed   UploadStatus = "failed"
)

// Upload tracks the state of one photo upload for an event.
type Upload struct {
	PhotoName    string       `json:"photo_name" gorm:"primaryKey"`
	EventName    string       `json:"event_name" gorm:"not null;index"`
	UploadStatus UploadStatus `json:"upload_status" gorm:"type:varchar(20);not null;default:'pending';check:upload_status IN ('pending','uploaded','failed')"`
	Event        *Event       `json:"-" gorm:"foreignKey:EventName;references:EventName;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
}

func (Upload) TableName() string { return "uploads" }
