package repository

import (
	"context"
	"slices"
	"sort"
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
// ON CONFLICT upsert in upsertMatches — (photo_id, user_id) is the identity of a
// match and distance is the value a rerun may correct — which is what makes an
// at-least-once delivery safe to apply twice.
//
// The delete and the upsert share one transaction, so a reader never sees a
// photo with its matches removed and not yet rewritten.
func (r *PhotoFaceRepository) ReplaceMatches(ctx context.Context, photoID, eventID uuid.UUID, matches []Match) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		matches = rankAndDedupeMatches(matches)

		keep := make([]uuid.UUID, 0, len(matches))
		for _, match := range matches {
			keep = append(keep, match.UserID)
		}

		remove := tx.WithContext(ctx).Where("photo_id = ?", photoID)
		if len(keep) > 0 {
			// NOT IN with an empty list matches nothing, which would leave a
			// photo that now has no matches still carrying its old ones.
			remove = remove.Where("user_id NOT IN ?", keep)
		}
		if err := remove.Delete(&models.PhotoFace{}).Error; err != nil {
			return err
		}

		return upsertMatches(tx.WithContext(ctx), photoID, eventID, matches)
	})
}

// rankAndDedupeMatches keeps one sighting per user — the best distance the
// result reported for them — and returns the survivors in ascending distance.
//
// A single INSERT cannot touch the same row twice: Postgres refuses it with
// "ON CONFLICT DO UPDATE command cannot affect row a second time", which would
// fail the whole result, so a result naming one user twice has to be collapsed
// before it is written. Which sighting survives is decided by distance, and it
// is decided here rather than left to the order the list arrived in: the peer
// sorts today, but nothing in the contract promises a ranking, and a list that
// named a user twice with the worse distance first would otherwise store the
// worse of the two as the match.
func rankAndDedupeMatches(matches []Match) []Match {
	// On a copy: the caller's slice is the decoder's, and sorting it underneath
	// the caller would be a surprise nothing here needs to cause.
	ranked := slices.Clone(matches)
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].Distance < ranked[j].Distance
	})

	seen := make(map[uuid.UUID]struct{}, len(ranked))
	deduplicated := make([]Match, 0, len(ranked))
	for _, match := range ranked {
		if _, duplicate := seen[match.UserID]; duplicate {
			continue
		}
		seen[match.UserID] = struct{}{}
		deduplicated = append(deduplicated, match)
	}
	return deduplicated
}

// upsertMatches writes one row per match, and is the only place a match row is
// written.
//
// Both halves of what a match write has to state are stated here and nowhere
// else: the identity of a match, which is the (photo_id, user_id) conflict
// target, and the fields a row carries. That is the point of the helper — every
// path that writes matches goes through it, so a change to either is a change
// all of them get.
//
// The conflict corrects the distance and the match time, the two values a
// redelivery may legitimately update, so applying the same delivery twice leaves
// one row per pair rather than an error or a duplicate.
//
// An empty list is a real answer — the peer saying the photo matched nobody —
// and Create refuses an empty slice, so it returns before touching the database.
func upsertMatches(tx *gorm.DB, photoID, eventID uuid.UUID, matches []Match) error {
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

	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "photo_id"}, {Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"distance", "updated_at"}),
	}).Create(&rows).Error
}
