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
//  3. Decide staleness *before* writing anything. A replay of an older result
//     must not reach the database at all — applying it and then noticing would
//     already have rolled the photo backwards.
//  4. Apply, then advance the ledger. The writes in step 4 are idempotent by
//     construction (matches are replaced rather than appended, and the status
//     moves through a guarded transition), so a crash between applying and
//     recording leaves a message that is safe to redeliver.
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

	latest, seen, err := s.results.Latest(ctx, result.JobKey)
	if err != nil {
		return fmt.Errorf("read result ledger for job %q: %w", result.JobKey, err)
	}
	if seen && !processedAt.After(latest) {
		// A duplicate delivery or a replay. Acknowledge it without applying:
		// this is the delivery the ledger exists to make free.
		return nil
	}

	if err := s.applyOutcome(ctx, photo, result); err != nil {
		return err
	}

	if _, err := s.results.Record(ctx, result.JobKey, result.PhotoID, processedAt); err != nil {
		return fmt.Errorf("record result for job %q: %w", result.JobKey, err)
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
