package repository

import (
	"context"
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

// MarkApplied records that the outcome behind a claim reached the database.
func (r *ProcessedResultRepository) MarkApplied(ctx context.Context, jobKey string) error {
	return r.db.WithContext(ctx).
		Model(&models.ProcessedResult{}).
		Where("job_key = ?", jobKey).
		Update("applied_at", time.Now()).Error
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
//     since a reprocessed photo keeps the same job key by design;
//   - a claim whose outcome never landed has a null applied_at, so the next
//     delivery lands and applies again, which is harmless because applying is
//     idempotent.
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
			// Taking the claim clears the marker, so if this attempt does not
			// finish, the next delivery knows to try again.
			"applied_at": gorm.Expr("NULL"),
		}),
		// The guard is the whole mechanism, and both branches are needed for
		// different reasons.
		//
		// The first admits a strictly newer result, which is a reprocess. The
		// second admits a claim that was never applied, which is what makes a
		// crashed attempt retryable rather than mistaken for a finished one —
		// but only for a result that is not *older* than the claim. Without the
		// second half of that condition, an older result being redelivered would
		// find the unapplied claim, take it, and overwrite a newer result's
		// work: the roll-back this ledger exists to prevent.
		Where: clause.Where{Exprs: []clause.Expression{
			gorm.Expr("processed_results.processed_at < ? OR (processed_results.applied_at IS NULL AND processed_results.processed_at <= ?)",
				entry.ProcessedAt, entry.ProcessedAt),
		}},
	}).Create(&entry)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}
