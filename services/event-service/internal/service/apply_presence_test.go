package service_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
)

// presenceFixture is a photo that was processed before the user a presence names
// registered — the case the whole feature exists for, and the state a photo
// spends most of its life in.
func presenceFixture(t *testing.T) (*applyFixture, uuid.UUID, uuid.UUID, contract.Presence) {
	t.Helper()

	eventID := uuid.New()
	photoID := uuid.New()

	fixture := newApplyFixture()
	fixture.photos.Photo = &models.Photo{
		ID:      photoID,
		EventID: eventID,
		JobKey:  contract.JobKey(eventID, photoID),
		Status:  models.PhotoStatusCompleted,
	}

	presence := contract.Presence{
		SchemaVersion: contract.SchemaVersion,
		MessageType:   contract.MessageTypePresence,
		EventID:       eventID,
		PhotoID:       photoID,
		UserID:        uuid.New(),
		Distance:      0.21,
		MatchedAt:     time.Now().Unix(),
	}

	return fixture, eventID, photoID, presence
}

func TestApplyPresenceStoresAMatch(t *testing.T) {
	fixture, eventID, photoID, presence := presenceFixture(t)

	if err := fixture.svc.ApplyPresence(context.Background(), presence); err != nil {
		t.Fatalf("ApplyPresence: %v", err)
	}

	// The photo is resolved by the id the message carries. A presence has no job
	// key to look a photo up by — that is the whole reason it names the photo
	// itself — so a lookup by anything else would be resolving a message this
	// one does not hold.
	if len(fixture.photos.Finds) != 1 || fixture.photos.Finds[0] != photoID {
		t.Errorf("looked up %v, want [%s]", fixture.photos.Finds, photoID)
	}

	if fixture.faces.AddCalls != 1 {
		t.Fatalf("AddMatch called %d times, want 1", fixture.faces.AddCalls)
	}
	if fixture.faces.AddPhotoID != photoID || fixture.faces.AddEventID != eventID {
		t.Errorf("match stored against photo %s of event %s, want %s of %s",
			fixture.faces.AddPhotoID, fixture.faces.AddEventID, photoID, eventID)
	}
	if len(fixture.faces.Added) != 1 {
		t.Fatalf("stored %d matches, want 1", len(fixture.faces.Added))
	}
	if fixture.faces.Added[0].UserID != presence.UserID {
		t.Errorf("match stored for user %s, want %s", fixture.faces.Added[0].UserID, presence.UserID)
	}
}

func TestApplyPresenceCarriesTheDistanceThroughUntouched(t *testing.T) {
	// The distance is the index's cosine comparison, where lower is better, and
	// it is the same value a result's match carries. Any arithmetic here — an
	// inversion into a confidence above all — would rank the user's photos
	// backwards, and the client would be shown the worst matches first.
	for _, distance := range []float64{0.0, 0.72} {
		t.Run(fmt.Sprintf("a distance of %v", distance), func(t *testing.T) {
			fixture, _, _, presence := presenceFixture(t)
			presence.Distance = distance

			if err := fixture.svc.ApplyPresence(context.Background(), presence); err != nil {
				t.Fatalf("ApplyPresence: %v", err)
			}

			if len(fixture.faces.Added) != 1 {
				t.Fatalf("stored %d matches, want 1", len(fixture.faces.Added))
			}
			if fixture.faces.Added[0].Distance != distance {
				t.Errorf("distance = %v, want %v untouched", fixture.faces.Added[0].Distance, distance)
			}
		})
	}
}

func TestApplyPresenceWritesNothingButTheMatch(t *testing.T) {
	// Every write a presence must not make is a way to lose something else, and
	// each of the three below is a separate one.
	fixture, _, _, presence := presenceFixture(t)

	if err := fixture.svc.ApplyPresence(context.Background(), presence); err != nil {
		t.Fatalf("ApplyPresence: %v", err)
	}

	// No ledger entry. processed_results is keyed on job_key, which a presence
	// does not have — the contract answers an empty string for one rather than
	// inventing a key. Routing it through Record under any key would claim that
	// key, and Record admits a later result for it only when the result is newer
	// or the claim is unapplied; either way a presence sitting under a result's
	// key is a row the ledger's own guard then argues with, and the delivery it
	// suppresses is a real result. The write here is idempotent on its own, so
	// there is nothing for a ledger entry to protect.
	if len(fixture.results.Recorded) != 0 {
		t.Errorf("the ledger recorded %v, but a presence answers no job and has no key to record it under", fixture.results.Recorded)
	}
	if len(fixture.results.Applied) != 0 {
		t.Errorf("the ledger marked %v applied, but a presence claims nothing", fixture.results.Applied)
	}

	// No status change. The additive upsert is the whole write: a photo the
	// forward path failed stays failed, and one still in flight simply gains a
	// row. A presence says the user is in the photo — it does not say the photo
	// was processed, and moving the row on the strength of it would tell a client
	// waiting on that photo that the work is finished.
	if len(fixture.photos.Completed) != 0 {
		t.Errorf("completed = %v, want nothing: a presence does not finish a photo", fixture.photos.Completed)
	}
	if len(fixture.photos.Failed) != 0 {
		t.Errorf("failed = %v, want nothing: a presence does not fail a photo", fixture.photos.Failed)
	}
	if len(fixture.photos.Queued) != 0 {
		t.Errorf("queued = %v, want nothing: a presence does not send a photo back through the pipeline", fixture.photos.Queued)
	}
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusCompleted {
		t.Errorf("status = %s, want %s — a presence moves no row", got, models.PhotoStatusCompleted)
	}

	// No ReplaceMatches. Its delete removes the rows its input does not name, and
	// a presence names one user — so reaching it would erase every other match the
	// photo holds, including the result's own, and a forward result produced
	// before this user registered can never put them back.
	if fixture.faces.ReplaceCalls != 0 {
		t.Error("a presence replaced the photo's matches")
	}
}

func TestApplyPresenceRefusesWhatItCanNeverApply(t *testing.T) {
	// Each of these is permanent: redelivering the same message cannot change
	// what the row is, so the queue must stop rather than cycle it.
	tests := []struct {
		name     string
		mutate   func(*applyFixture, *contract.Presence)
		wantCode string
	}{
		{
			// A photo row is created before its job is published, so a presence
			// naming a photo this service holds no row for names one that is
			// gone — the event was deleted and the photo with it. Nothing about
			// redelivery brings it back.
			name: "a photo id nothing knows",
			mutate: func(f *applyFixture, _ *contract.Presence) {
				f.photos.FindErr = interfaces.ErrPhotoNotFound
			},
			wantCode: "unknown_photo",
		},
		{
			// The pair is the peer's copy of what this service stored, so a
			// message naming a photo of another event is forged or corrupt — and
			// applying it would attach a match to a photo it does not belong to,
			// in an event the user may not even appear in.
			name: "an event id that is not the one the photo belongs to",
			mutate: func(_ *applyFixture, p *contract.Presence) {
				p.EventID = uuid.New()
			},
			wantCode: "identifier_mismatch",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, presence := presenceFixture(t)
			test.mutate(fixture, &presence)

			err := fixture.svc.ApplyPresence(context.Background(), presence)
			if err == nil {
				t.Fatal("ApplyPresence returned nil, want a refusal")
			}

			var refusal *contract.Error
			if !errors.As(err, &refusal) {
				t.Fatalf("error = %v (%T), want a *contract.Error", err, err)
			}
			if refusal.Code != test.wantCode {
				t.Errorf("code = %q, want %q", refusal.Code, test.wantCode)
			}
			// Both name the photo, because the photo is what the message carries
			// and what a reader has to go and look at.
			if refusal.Field != "photo_id" {
				t.Errorf("field = %q, want %q", refusal.Field, "photo_id")
			}
			if !refusal.Permanent {
				t.Error("refusal is not marked permanent, so the queue would redeliver it forever")
			}
			// A refused message wrote nothing.
			if fixture.faces.AddCalls != 0 {
				t.Errorf("AddMatch called %d times for a presence that was refused", fixture.faces.AddCalls)
			}
		})
	}
}

func TestApplyPresenceStoresAMatchForAFailedPhoto(t *testing.T) {
	// The scan probes the faces stored at ingest, and those rows exist whether or
	// not the rest of that photo's processing succeeded — so a presence can
	// arrive for a photo whose forward path failed. The match it carries is a
	// fact about the photo, and refusing it would drop the one kind of finding
	// the late registrant cannot get any other way.
	fixture, _, photoID, presence := presenceFixture(t)
	fixture.photos.Photo.Status = models.PhotoStatusFailed
	fixture.photos.Photo.FailureCode = "undecodable_image"

	if err := fixture.svc.ApplyPresence(context.Background(), presence); err != nil {
		t.Fatalf("ApplyPresence: %v", err)
	}

	if fixture.faces.AddCalls != 1 || len(fixture.faces.Added) != 1 {
		t.Fatalf("AddMatch called %d times (%d stored), want the match stored on a failed photo",
			fixture.faces.AddCalls, len(fixture.faces.Added))
	}
	if fixture.faces.AddPhotoID != photoID {
		t.Errorf("match stored against photo %s, want %s", fixture.faces.AddPhotoID, photoID)
	}

	// And the photo stays failed. Failure is terminal, the transition table
	// refuses to move it out, and nothing about a match changes what the photo's
	// own processing did.
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusFailed {
		t.Errorf("status = %s, want %s — a presence adds a row, it does not resurrect the photo", got, models.PhotoStatusFailed)
	}
	if len(fixture.photos.Completed) != 0 {
		t.Errorf("completed = %v, want nothing for a failed photo", fixture.photos.Completed)
	}
}

func TestApplyPresenceLeavesTransientFailuresForRedelivery(t *testing.T) {
	// The polarity matters more than the value: a plain error tells the queue the
	// work might succeed later, so the message survives to be retried. Marking one
	// of these permanent would have the queue delete a match this service could
	// still store, which is the failure mode the whole arm exists to avoid.
	tests := []struct {
		name   string
		mutate func(*applyFixture)
	}{
		{name: "finding the photo fails", mutate: func(f *applyFixture) { f.photos.FindErr = errors.New("connection refused") }},
		{name: "storing the match fails", mutate: func(f *applyFixture) { f.faces.AddErr = errors.New("connection refused") }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, presence := presenceFixture(t)
			test.mutate(fixture)

			err := fixture.svc.ApplyPresence(context.Background(), presence)
			if err == nil {
				t.Fatal("ApplyPresence returned nil, want an error")
			}

			var refusal *contract.Error
			if errors.As(err, &refusal) && refusal.Permanent {
				t.Fatalf("error %v is marked permanent, so a retryable failure would be dropped", err)
			}
		})
	}
}
