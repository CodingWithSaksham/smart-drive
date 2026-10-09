package repository

import (
	"context"
	"errors"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"gorm.io/gorm"
)

var ErrUploadNotFound = errors.New("upload not found")

type UploadRepository struct{ db *gorm.DB }

func NewUploadRepository(db *gorm.DB) *UploadRepository { return &UploadRepository{db: db} }
func (r *UploadRepository) Create(ctx context.Context, item *models.Upload) error {
	return r.db.WithContext(ctx).Create(item).Error
}
func (r *UploadRepository) FindByPhotoName(ctx context.Context, name string) (*models.Upload, error) {
	var item models.Upload
	err := r.db.WithContext(ctx).First(&item, "photo_name = ?", name).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUploadNotFound
	}
	return &item, err
}
func (r *UploadRepository) ListByEvent(ctx context.Context, name string) ([]models.Upload, error) {
	var items []models.Upload
	err := r.db.WithContext(ctx).Where("event_name = ?", name).Find(&items).Error
	return items, err
}
func (r *UploadRepository) Update(ctx context.Context, item *models.Upload) error {
	return r.db.WithContext(ctx).Save(item).Error
}
func (r *UploadRepository) Delete(ctx context.Context, name string) error {
	result := r.db.WithContext(ctx).Delete(&models.Upload{}, "photo_name = ?", name)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrUploadNotFound
	}
	return nil
}
