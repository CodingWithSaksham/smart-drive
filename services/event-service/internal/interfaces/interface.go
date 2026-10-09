package interfaces

import (
	"context"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
)

// EventRepository is the contract used by eventHandler.
type EventRepository interface {
	Create(context.Context, *models.Event) error
	FindByName(context.Context, string) (*models.Event, error)
	List(context.Context) ([]models.Event, error)
	Update(context.Context, *models.Event) error
	Delete(context.Context, string) error
}

// UploadRepository is the CRUD contract for upload records.
type UploadRepository interface {
	Create(context.Context, *models.Upload) error
	FindByPhotoName(context.Context, string) (*models.Upload, error)
	ListByEvent(context.Context, string) ([]models.Upload, error)
	Update(context.Context, *models.Upload) error
	Delete(context.Context, string) error
}

// PhotoFaceRepository is the CRUD contract for face records.
type PhotoFaceRepository interface {
	Create(context.Context, *models.PhotoFace) error
	FindByID(context.Context, uint) (*models.PhotoFace, error)
	ListByEvent(context.Context, string) ([]models.PhotoFace, error)
	Update(context.Context, *models.PhotoFace) error
	Delete(context.Context, uint) error
}

// Cache is the small Redis surface required by handlers and services.
type Cache interface {
	Set(context.Context, string, []byte, time.Duration) error
	Get(context.Context, string) ([]byte, error)
	Del(context.Context, string) error
}
