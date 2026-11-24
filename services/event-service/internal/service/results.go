package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
)

// ApplyResult records the outcome of one job against the photo it names.
//
// It is the consumer's handler: the queue decides how a message is delivered,
// and this decides what the outcome means. The error it returns is the whole of
// that contract — a *contract.Error with Permanent set means redelivery cannot
// help, and anything else means it might.
//
// The order of the steps is the design:
//
//  1. Correlate. A result names a job, and the photo is found by that key. A key
//     nothing knows is not retryable: the rows it referred to are gone, and
//     redelivering will not bring them back.
//  2. Cross-check the identifiers. They are the peer's copy of what this service
//     sent, so a message naming a photo of a different event is forged or
//     corrupt, and applying it would attach matches to a photo they do not
//     belong to.
//  3. Claim the result in the ledger, which is what decides staleness. The claim
//     is one conditional upsert, so of two deliveries racing on one job key
//     exactly one proceeds; a read taken before the write would let both.
//  4. Apply, then mark the claim applied. The writes here are idempotent by
//     construction — matches are replaced rather than appended, and the status
//     moves through a guarded transition — so a redelivery of a claimed result
//     is harmless. A failure leaves the claim unapplied rather than withdrawing
//     it, and that is what makes the redelivery land: Record admits a claim
//     whose applied_at is null, so the next delivery retries an attempt that
//     died instead of reading it as the duplicate it is not. The marker is
//     written only once the outcome is durable, so nothing is ever marked
//     applied that did not land.
func (s *EventService) ApplyResult(ctx context.Context, result contract.Result) error {
	photo, err := s.photos.FindByJobKey(ctx, result.JobKey)
	if err != nil {
		if errors.Is(err, interfaces.ErrPhotoNotFound) {
			return refusal("unknown_job_key", "job_key")
		}
		return fmt.Errorf("find photo for job %q: %w", result.JobKey, err)
	}

	if photo.ID != result.PhotoID || photo.EventID != result.EventID {
		log.Printf("result: job %q names photo %s of event %s, but this service has photo %s of event %s",
			result.JobKey, result.PhotoID, result.EventID, photo.ID, photo.EventID)
		return refusal("identifier_mismatch", "photo_id")
	}

	processedAt := time.Unix(result.ProcessedAt, 0).UTC()

	// The ledger decides first, and it decides atomically: Record advances only
	// when this result is newer than what has been applied, so of two deliveries
	// racing on one job key exactly one is told to proceed.
	//
	// Reading the ledger and writing it later — which is what this did — let
	// both racers pass the read and both apply, and the older of the two then
	// overwrote the newer ranking. The staleness guard has to be the write
	// itself, not a read taken before it.
	applied, err := s.results.Record(ctx, result.JobKey, result.PhotoID, processedAt)
	if err != nil {
		return fmt.Errorf("record result for job %q: %w", result.JobKey, err)
	}
	if !applied {
		// A duplicate delivery or a replay. Acknowledge it without applying:
		// this is the delivery the ledger exists to make free.
		return nil
	}

	if err := s.applyOutcome(ctx, photo, result); err != nil {
		// The claim stays unapplied, so the next delivery lands and tries again.
		// Nothing has to be undone: that is the point of recording the claim and
		// its completion separately.
		return err
	}

	if err := s.results.MarkApplied(ctx, result.JobKey); err != nil {
		// The outcome is durable; only its marker is missing, and an unmarked
		// claim is one a redelivery re-applies — which the writes above are
		// idempotent enough to survive.
		log.Printf("result: job %q applied but its ledger entry was not marked, so a redelivery will apply it again: %v", result.JobKey, err)
	}

	return nil
}

// ApplyPresence stores the one match a retroactive scan found in a photo.
//
// It is the results queue's other message, and it is not a result: it answers no
// job, so there is no key to correlate and no ledger entry to claim, and the
// photo it is about is one the message names itself rather than one this service
// resolves. What it says is that a user who registered after the photo was
// processed appears in it — the scan probed the faces stored when the photo was
// ingested — so applying one adds a row to a photo that is already finished
// rather than re-deciding anything about that photo.
//
// The order of the steps mirrors ApplyResult's, and where it stops is the
// design:
//
//  1. Find the photo by the id the message carries. A photo this service holds
//     no row for is not retryable: the row is written before its job is
//     published, so a presence naming one that is not there is naming a row that
//     is gone — the event was deleted and the photo with it — and redelivering
//     cannot bring it back.
//  2. Cross-check the event id. It is the peer's copy of what this service
//     stored, so a message naming a photo of another event is forged or
//     corrupt, and applying it would attach a match to a photo — and so to an
//     event — the user has nothing to do with.
//  3. Add the match, and stop. The write is additive and idempotent by
//     construction: it upserts on (photo_id, user_id), so a redelivery corrects
//     a distance rather than adding a second row for the pair, and it touches no
//     other row of the photo.
//
// What it does not do is as much of the design as what it does. It claims no
// ledger entry, because processed_results is keyed on job_key and a presence has
// none: a claim under the empty string, or under any invented key, is a row the
// ledger's own staleness guard then argues with — and the delivery that costs is
// a real result's, since a result whose key was claimed by a presence reads as a
// stale duplicate and is acknowledged without being applied, so its outcome
// would vanish with no error anywhere. It moves no status, because the additive
// row is the whole write: a photo the forward path failed stays failed, and one
// still in flight simply gains a row. And it never replaces the photo's matches,
// because a replace deletes the rows its input does not name — and this input
// names one user, so every other match the photo holds, the result's own among
// them, would be erased by it.
func (s *EventService) ApplyPresence(ctx context.Context, presence contract.Presence) error {
	photo, err := s.photos.FindByID(ctx, presence.PhotoID)
	if err != nil {
		if errors.Is(err, interfaces.ErrPhotoNotFound) {
			return refusal("unknown_photo", "photo_id")
		}
		return fmt.Errorf("find photo %s for a presence: %w", presence.PhotoID, err)
	}

	if photo.EventID != presence.EventID {
		log.Printf("presence: photo %s belongs to event %s, but the presence names event %s",
			presence.PhotoID, photo.EventID, presence.EventID)
		return refusal("identifier_mismatch", "photo_id")
	}

	if err := s.faces.AddMatch(ctx, photo.ID, photo.EventID, models.Match{
		UserID:   presence.UserID,
		Distance: presence.Distance,
	}); err != nil {
		return fmt.Errorf("add match to photo %s: %w", photo.ID, err)
	}

	return nil
}

// applyOutcome moves the photo to the state its result describes.
func (s *EventService) applyOutcome(ctx context.Context, photo *models.Photo, result contract.Result) error {
	switch result.Status {
	case contract.StatusCompleted:
		matches := make([]models.Match, 0, len(result.Matches))
		for _, match := range result.Matches {
			matches = append(matches, models.Match{UserID: match.UserID, Distance: match.Distance})
		}

		// Checked before anything is written. The guarded UPDATE would refuse the
		// move anyway, but by then the matches are stored — and a photo the table
		// will not complete would be left holding this result's matches, which
		// nothing removes.
		if !photo.Status.CanTransitionTo(models.PhotoStatusCompleted) {
			log.Printf("result: photo %s is %s and cannot complete; refusing", photo.ID, photo.Status)
			return refusal("illegal_transition", "status")
		}

		// Replaced, not appended. A rerun is the authoritative answer for the
		// photo, so a user it no longer reports must not stay matched from an
		// earlier one — and the replacement is what makes a duplicate delivery
		// harmless.
		if err := s.faces.ReplaceMatches(ctx, photo.ID, photo.EventID, matches); err != nil {
			return fmt.Errorf("replace matches for photo %s: %w", photo.ID, err)
		}

		// An empty match list is a success, not an absence of one: it is how the
		// peer says "processed, nothing found", and the only way a client stops
		// waiting for this photo.
		if err := s.photos.MarkCompleted(ctx, photo.ID, int(result.FacesDetected)); err != nil {
			return classifyOutcome(err, photo.ID)
		}
		return nil

	case contract.StatusFailed:
		code := "processing_failed"
		if result.Error != nil && *result.Error != "" {
			code = *result.Error
		}
		if err := s.photos.MarkFailed(ctx, photo.ID, code); err != nil {
			return classifyOutcome(err, photo.ID)
		}
		return nil

	default:
		// DecodeResult refuses a third status, so reaching here means a Result
		// built in-process rather than one read off the queue.
		return refusal("unknown_status", "status")
	}
}

// classifyOutcome turns a refused lifecycle move into a permanent refusal. The
// row is in a state the table will not move it out of, and redelivering the
// message cannot change what the row is.
func classifyOutcome(err error, photoID uuid.UUID) error {
	if errors.Is(err, interfaces.ErrIllegalTransition) {
		log.Printf("result: photo %s refused the transition", photoID)
		return refusal("illegal_transition", "status")
	}
	return fmt.Errorf("record outcome for photo %s: %w", photoID, err)
}

// refusal is a result this service will never be able to apply.
func refusal(code, field string) error {
	return &contract.Error{Code: code, Field: field, Permanent: true}
}
