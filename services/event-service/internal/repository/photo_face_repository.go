package repository

import (
	"context"
	"errors"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"gorm.io/gorm"
)

var ErrPhotoFaceNotFound = errors.New("photo face not found")

type PhotoFaceRepository struct{ db *gorm.DB }

func NewPhotoFaceRepository(db *gorm.DB) *PhotoFaceRepository { return &PhotoFaceRepository{db: db} }
func (r *PhotoFaceRepository) Create(ctx context.Context, item *models.PhotoFace) error {
	return r.db.WithContext(ctx).Create(item).Error
}
func (r *PhotoFaceRepository) FindByID(ctx context.Context, id uint) (*models.PhotoFace, error) {
	var item models.PhotoFace
	err := r.db.WithContext(ctx).First(&item, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrPhotoFaceNotFound
	}
	return &item, err
}
func (r *PhotoFaceRepository) ListByEvent(ctx context.Context, name string) ([]models.PhotoFace, error) {
	var items []models.PhotoFace
	err := r.db.WithContext(ctx).Where("event_name = ?", name).Find(&items).Error
	return items, err
}
func (r *PhotoFaceRepository) Update(ctx context.Context, item *models.PhotoFace) error {
	return r.db.WithContext(ctx).Save(item).Error
}
func (r *PhotoFaceRepository) Delete(ctx context.Context, id uint) error {
	result := r.db.WithContext(ctx).Delete(&models.PhotoFace{}, id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrPhotoFaceNotFound
	}
	return nil
}
