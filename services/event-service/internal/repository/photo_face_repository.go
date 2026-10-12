package repository

import (
	"context"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type PhotoFaceRepository struct{ db *gorm.DB }

func NewPhotoFaceRepository(db *gorm.DB) *PhotoFaceRepository { return &PhotoFaceRepository{db: db} }

// Match is one user the peer found in a photo. It is the models type: the
// handlers' contract names it too, and a repository-local copy would put the
// storage layer inside that contract.
type Match = models.Match

// ReplaceMatches makes the stored matches for a photo exactly the ones a result
// reported.
//
// It is a replace rather than an append for the reason reprocessing exists: a
// second run is the authoritative answer, and a user it no longer reports must
// not stay matched from the first. Within the surviving set the write is the
// ON CONFLICT upsert the design calls for — (photo_id, user_id) is the identity
// of a match and distance is the value a rerun may correct — which is what makes
// an at-least-once delivery safe to apply twice.
//
// The delete and the upsert share one transaction, so a reader never sees a
// photo with its matches removed and not yet rewritten.
func (r *PhotoFaceRepository) ReplaceMatches(ctx context.Context, photoID, eventID uuid.UUID, matches []Match) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Nothing in the contract forbids a result from naming one user twice,
		// and a single INSERT cannot touch the same row twice: Postgres refuses
		// it with "ON CONFLICT DO UPDATE command cannot affect row a second
		// time", which would fail the whole result. The list is a ranking by
		// ascending distance, so the first sighting of a user is the one that
		// placed them and the later ones add nothing.
		seen := make(map[uuid.UUID]struct{}, len(matches))
		keep := make([]uuid.UUID, 0, len(matches))
		deduplicated := make([]Match, 0, len(matches))
		for _, match := range matches {
			if _, duplicate := seen[match.UserID]; duplicate {
				continue
			}
			seen[match.UserID] = struct{}{}
			keep = append(keep, match.UserID)
			deduplicated = append(deduplicated, match)
		}
		matches = deduplicated

		remove := tx.WithContext(ctx).Where("photo_id = ?", photoID)
		if len(keep) > 0 {
			// NOT IN with an empty list matches nothing, which would leave a
			// photo that now has no matches still carrying its old ones.
			remove = remove.Where("user_id NOT IN ?", keep)
		}
		if err := remove.Delete(&models.PhotoFace{}).Error; err != nil {
			return err
		}

		if len(matches) == 0 {
			return nil
		}

		now := time.Now()
		rows := make([]models.PhotoFace, 0, len(matches))
		for _, match := range matches {
			rows = append(rows, models.PhotoFace{
				ID:        uuid.New(),
				PhotoID:   photoID,
				EventID:   eventID,
				UserID:    match.UserID,
				Distance:  match.Distance,
				CreatedAt: now,
				UpdatedAt: now,
			})
		}

		return tx.WithContext(ctx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "photo_id"}, {Name: "user_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"distance", "updated_at"}),
		}).Create(&rows).Error
	})
}

// ListByPhoto returns a photo's matches, best (lowest distance) first.
func (r *PhotoFaceRepository) ListByPhoto(ctx context.Context, photoID uuid.UUID) ([]models.PhotoFace, error) {
	faces := make([]models.PhotoFace, 0)
	err := r.db.WithContext(ctx).
		Where("photo_id = ?", photoID).
		Order("distance").
		Find(&faces).Error
	return faces, err
}
