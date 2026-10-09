package repository

import (
	"context"
	"errors"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"gorm.io/gorm"
)

var ErrEventNotFound = errors.New("event not found")

type EventRepository struct{ db *gorm.DB }

func NewEventRepository(db *gorm.DB) *EventRepository { return &EventRepository{db: db} }
func (r *EventRepository) Create(ctx context.Context, event *models.Event) error {
	return r.db.WithContext(ctx).Create(event).Error
}
func (r *EventRepository) FindByName(ctx context.Context, name string) (*models.Event, error) {
	var event models.Event
	if err := r.db.WithContext(ctx).Where("event_name = ?", name).First(&event).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrEventNotFound
		}
		return nil, err
	}
	return &event, nil
}
func (r *EventRepository) List(ctx context.Context) ([]models.Event, error) {
	var events []models.Event
	err := r.db.WithContext(ctx).Order("id").Find(&events).Error
	return events, err
}
func (r *EventRepository) Update(ctx context.Context, event *models.Event) error {
	return r.db.WithContext(ctx).Save(event).Error
}
func (r *EventRepository) Delete(ctx context.Context, name string) error {
	result := r.db.WithContext(ctx).Where("event_name = ?", name).Delete(&models.Event{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrEventNotFound
	}
	return nil
}
