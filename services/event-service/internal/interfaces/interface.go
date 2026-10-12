package interfaces

import (
	"context"
	"crypto/rsa"
	"errors"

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

// KeyStore supplies the public key that verifies a token's signature.
type KeyStore interface {
	PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error)
}

// ErrKeyNotFound reports that no cached key matches a token's kid.
//
// It is a fact about the token, not about the store, which is why middleware
// answers 401 for it and 503 for every other KeyStore error: a client that
// re-authenticates because the key store is down would be re-authenticating
// against a broken dependency.
var ErrKeyNotFound = errors.New("no matching key")
