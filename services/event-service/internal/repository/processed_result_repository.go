package repository

import (
	"context"
	"errors"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ProcessedResultRepository struct{ db *gorm.DB }

func NewProcessedResultRepository(db *gorm.DB) *ProcessedResultRepository {
	return &ProcessedResultRepository{db: db}
}

// Latest returns when the peer processed the newest result already applied for a
// job key. A missing row is not an error: it means nothing has been applied yet.
func (r *ProcessedResultRepository) Latest(ctx context.Context, jobKey string) (time.Time, bool, error) {
	var entry models.ProcessedResult
	err := r.db.WithContext(ctx).First(&entry, "job_key = ?", jobKey).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return entry.ProcessedAt, true, nil
}

// Record advances the ledger for a result and reports whether it should be
// applied.
//
// The ledger is keyed by job key, and a write only lands when the incoming
// result is *newer* than what is already recorded. That single condition
// answers all three delivery problems at once:
//
//   - a duplicate delivery carries the same processed_at, so it does not land
//     and is acknowledged without being applied a second time;
//   - a replay of an older result carries an earlier processed_at, so it cannot
//     roll the photo back to a state it has already moved past;
//   - a genuine reprocess carries a later processed_at, so it does land — which
//     is the case a plain "have I seen this key" check would wrongly refuse,
//     since a reprocessed photo keeps the same job key by design.
//
// It is expressed as one conditional upsert rather than a read followed by a
// write, so two consumers racing on the same message cannot both decide they
// are the one that should apply it.
func (r *ProcessedResultRepository) Record(ctx context.Context, jobKey string, photoID uuid.UUID, processedAt time.Time) (bool, error) {
	entry := models.ProcessedResult{
		JobKey:      jobKey,
		PhotoID:     photoID,
		ProcessedAt: processedAt,
		RecordedAt:  time.Now(),
	}

	result := r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "job_key"}},
		DoUpdates: clause.Assignments(map[string]any{
			"photo_id":     entry.PhotoID,
			"processed_at": entry.ProcessedAt,
			"recorded_at":  entry.RecordedAt,
		}),
		// The guard on the update is the whole mechanism: without it, a stale
		// replay would overwrite a newer row's timestamp and, worse, let the
		// caller believe the stale result was worth applying.
		Where: clause.Where{Exprs: []clause.Expression{
			gorm.Expr("processed_results.processed_at < ?", entry.ProcessedAt),
		}},
	}).Create(&entry)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}
