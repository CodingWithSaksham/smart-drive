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
// reported — of the rows it wrote.
//
// It is a replace rather than an append for the reason reprocessing exists: a
// second run is the authoritative answer, and a user it no longer reports must
// not stay matched from the first. Within the surviving set the write is the
// ON CONFLICT upsert the design calls for — (photo_id, user_id) is the identity
// of a match and distance is the value a rerun may correct — which is what makes
// an at-least-once delivery safe to apply twice.
//
// What it replaces is its own rows, never the photo's. A user who registers
// after the photo was processed is matched to it by a later scan, whose finding
// is stored as a presence row; a result produced before that registration cannot
// name them, so a delete over every row of the photo would silently remove a
// match this result never had the information to report — and the scan has
// already run, so nothing would put it back. `source` is what tells the two
// apart, and it is why the delete carries `source = 'result'`.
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

		// The source condition is not an optimisation and must not be dropped: it
		// is what keeps a row this path does not own, which the list below cannot
		// name and therefore cannot be said to have omitted. Everything else the
		// clause holds is about the rows a result did write.
		remove := tx.WithContext(ctx).Where("photo_id = ?", photoID).Where("source = ?", "result")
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
				Source:    "result",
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

// AddMatch records one match a retroactive scan found, leaving every other row
// of the photo alone.
//
// It is the additive half of the pair, because that is what a presence carries:
// one (photo, user, distance) for a user who registered after the photo was
// processed, and no ranking of the photo's other users. Replacing a photo with
// it would erase a forward result that is still the authority for everyone else
// in the frame, and would have nothing to order the remaining rows by.
//
// The write is the same ON CONFLICT upsert as ReplaceMatches, for the same
// reason: (photo_id, user_id) is the identity of a match, so an at-least-once
// delivery redelivers the same presence and corrects the distance rather than
// adding a second row for the pair.
//
// The row is written as source "presence", which is what keeps it through a
// later ReplaceMatches that cannot name its user; and the source is deliberately
// not among the columns the conflict updates, so a row a result wrote stays a
// result's and keeps being replaced by the forward path. Only the distance
// moves, which is the one value a redelivered presence may correct.
func (r *PhotoFaceRepository) AddMatch(ctx context.Context, photoID, eventID uuid.UUID, match models.Match) error {
	now := time.Now()
	row := models.PhotoFace{
		ID:        uuid.New(),
		PhotoID:   photoID,
		EventID:   eventID,
		UserID:    match.UserID,
		Distance:  match.Distance,
		Source:    "presence",
		CreatedAt: now,
		UpdatedAt: now,
	}

	return r.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "photo_id"}, {Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"distance", "updated_at"}),
	}).Create(&row).Error
}
