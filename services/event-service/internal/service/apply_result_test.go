package service_test

import (
	"context"
	"errors"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/google/uuid"
)

// applyFixture is the service on its own, without the HTTP layer: these are the
// rules a delivered result is held to, and none of them are about HTTP.
type applyFixture struct {
	svc     *service.EventService
	photos  *testutil.FakePhotos
	faces   *testutil.FakeFaces
	results *testutil.FakeResults
	jobs    *testutil.FakeJobs
	blobs   *testutil.FakeBlobs
}

func newApplyFixture() *applyFixture { return newApplyFixtureWith(testutil.EventsSettings()) }

// newApplyFixtureWith is the same fixture over different settings, for the one
// test that has to change one — the sweeper's interval, which is otherwise the
// only part of the sweeper nothing can observe.
func newApplyFixtureWith(settings service.ServiceSettings) *applyFixture {
	photos := &testutil.FakePhotos{}
	faces := &testutil.FakeFaces{}
	results := &testutil.FakeResults{}
	jobs := &testutil.FakeJobs{}
	blobs := &testutil.FakeBlobs{}

	svc, err := service.NewEventService(&testutil.FakeEvents{}, photos, faces, results, blobs, jobs, settings)
	if err != nil {
		panic(err)
	}

	return &applyFixture{
		svc:     svc,
		photos:  photos,
		faces:   faces,
		results: results,
		jobs:    jobs,
		blobs:   blobs,
	}
}

// claim seeds the ledger with the row a previous delivery of this key left: the
// peer's processed_at for it, and whether the outcome behind that claim reached
// the database.
//
// Seeded rather than taken through the fake's own Record, because what these
// tests are about is a delivery arriving to find this state — a Record call
// would also append to the fake's audit slices, and those are the assertions.
func claim(fixture *applyFixture, jobKey string, processedAt time.Time, applied bool) {
	if fixture.results.Ledger == nil {
		fixture.results.Ledger = map[string]testutil.LedgerRow{}
	}
	fixture.results.Ledger[jobKey] = testutil.LedgerRow{ProcessedAt: processedAt, Applied: applied}
}

// resultFixture is one photo mid-pipeline, and a result naming it.
func resultFixture(t *testing.T) (*applyFixture, uuid.UUID, uuid.UUID, contract.Result) {
	t.Helper()

	eventID := uuid.New()
	photoID := uuid.New()
	jobKey := contract.JobKey(eventID, photoID)

	fixture := newApplyFixture()
	fixture.photos.Photo = &models.Photo{
		ID:      photoID,
		EventID: eventID,
		JobKey:  jobKey,
		Status:  models.PhotoStatusQueued,
	}

	result := contract.Result{
		SchemaVersion: contract.SchemaVersion,
		JobKey:        jobKey,
		EventID:       eventID,
		PhotoID:       photoID,
		Status:        contract.StatusCompleted,
		FacesDetected: 2,
		Matches: []contract.Match{
			{UserID: uuid.New(), Distance: 0.18},
			{UserID: uuid.New(), Distance: 0.42},
		},
		ProcessedAt: time.Now().Unix(),
	}

	return fixture, eventID, photoID, result
}

func TestApplyResultStoresAMatch(t *testing.T) {
	fixture, eventID, photoID, result := resultFixture(t)

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult: %v", err)
	}

	if fixture.faces.ReplaceCalls != 1 {
		t.Fatalf("ReplaceMatches called %d times, want 1", fixture.faces.ReplaceCalls)
	}
	if fixture.faces.ReplacePhotoID != photoID || fixture.faces.ReplaceEventID != eventID {
		t.Errorf("matches stored against photo %s of event %s, want %s of %s",
			fixture.faces.ReplacePhotoID, fixture.faces.ReplaceEventID, photoID, eventID)
	}
	if len(fixture.faces.Replaced) != 2 {
		t.Fatalf("stored %d matches, want 2", len(fixture.faces.Replaced))
	}
	// The distance is carried through untouched: it is a cosine distance where
	// lower is better, and any arithmetic here would invert the ranking.
	if fixture.faces.Replaced[0].Distance != 0.18 {
		t.Errorf("first distance = %v, want 0.18", fixture.faces.Replaced[0].Distance)
	}

	if len(fixture.photos.Completed) != 1 || fixture.photos.Completed[0] != photoID {
		t.Errorf("completed = %v, want [%s]", fixture.photos.Completed, photoID)
	}
	if fixture.photos.FacesDetected != 2 {
		t.Errorf("faces detected = %d, want 2", fixture.photos.FacesDetected)
	}
	if len(fixture.results.Recorded) != 1 {
		t.Errorf("ledger recorded %v, want the job key once", fixture.results.Recorded)
	}
}

func TestApplyResultTreatsAnEmptyMatchListAsSuccess(t *testing.T) {
	// "Processed, nothing found" is how the peer distinguishes a photo nobody
	// matched from one still pending. Refusing it, or leaving the photo queued,
	// leaves the client waiting forever on a photo that will never change.
	fixture, _, photoID, result := resultFixture(t)
	result.Matches = nil
	result.FacesDetected = 0

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult: %v", err)
	}

	if fixture.faces.ReplaceCalls != 1 {
		t.Errorf("ReplaceMatches called %d times, want 1 — an empty list still replaces", fixture.faces.ReplaceCalls)
	}
	if len(fixture.faces.Replaced) != 0 {
		t.Errorf("stored %d matches, want none", len(fixture.faces.Replaced))
	}
	if len(fixture.photos.Completed) != 1 || fixture.photos.Completed[0] != photoID {
		t.Errorf("completed = %v, want [%s]", fixture.photos.Completed, photoID)
	}
}

func TestApplyResultStoresAFailure(t *testing.T) {
	fixture, _, photoID, result := resultFixture(t)
	code := "undecodable_image"
	result.Status = contract.StatusFailed
	result.Matches = nil
	result.Error = &code

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult: %v", err)
	}

	if len(fixture.photos.Failed) != 1 || fixture.photos.Failed[photoID] != code {
		t.Errorf("failed = %v, want %s -> %q", fixture.photos.Failed, photoID, code)
	}
	if fixture.faces.ReplaceCalls != 0 {
		t.Error("a failed result wrote matches")
	}
	if len(fixture.photos.Completed) != 0 {
		t.Error("a failed result marked the photo completed")
	}
}

func TestApplyResultRefusesWhatItCanNeverApply(t *testing.T) {
	// Each of these is a permanent refusal: redelivering the same message cannot
	// change the outcome, so the queue must stop rather than cycle it.
	tests := []struct {
		name     string
		mutate   func(*applyFixture, *contract.Result)
		wantCode string
	}{
		{
			name: "a job key nothing knows",
			mutate: func(f *applyFixture, _ *contract.Result) {
				f.photos.FindErr = interfaces.ErrPhotoNotFound
			},
			wantCode: "unknown_job_key",
		},
		{
			// The identifiers are the peer's copy of what this service sent. A
			// mismatch means forged or corrupt, and applying it would attach
			// matches to a photo they do not belong to.
			name: "a photo id that is not the one the job names",
			mutate: func(_ *applyFixture, r *contract.Result) {
				r.PhotoID = uuid.New()
			},
			wantCode: "identifier_mismatch",
		},
		{
			name: "an event id that is not the one the photo belongs to",
			mutate: func(_ *applyFixture, r *contract.Result) {
				r.EventID = uuid.New()
			},
			wantCode: "identifier_mismatch",
		},
		{
			// The row is in a state the transition table will not move it out
			// of, and no number of redeliveries changes what the row is.
			name: "a lifecycle that refuses the move",
			mutate: func(f *applyFixture, _ *contract.Result) {
				f.photos.MarkErr = interfaces.ErrIllegalTransition
			},
			wantCode: "illegal_transition",
		},
		{
			name: "a status that is neither terminal state",
			mutate: func(_ *applyFixture, r *contract.Result) {
				r.Status = "processing"
			},
			wantCode: "unknown_status",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, result := resultFixture(t)
			test.mutate(fixture, &result)

			err := fixture.svc.ApplyResult(context.Background(), result)
			if err == nil {
				t.Fatal("ApplyResult returned nil, want a refusal")
			}

			var refusal *contract.Error
			if !errors.As(err, &refusal) {
				t.Fatalf("error = %v (%T), want a *contract.Error", err, err)
			}
			if refusal.Code != test.wantCode {
				t.Errorf("code = %q, want %q", refusal.Code, test.wantCode)
			}
			if !refusal.Permanent {
				t.Error("refusal is not marked permanent, so the queue would redeliver it forever")
			}
			// A refusal may still have claimed the ledger — the claim is taken
			// before the outcome is applied, and that ordering is what makes a
			// crashed attempt retryable. What must not happen is an *applied*
			// marker, which would tell a redelivery there is nothing to do.
			for _, jobKey := range fixture.results.Applied {
				t.Errorf("a refused result was marked applied: %q", jobKey)
			}
		})
	}
}

func TestApplyResultSkipsADuplicateOrStaleDelivery(t *testing.T) {
	tests := []struct {
		name      string
		processed func(base int64) int64
	}{
		{name: "the same result delivered twice", processed: func(base int64) int64 { return base }},
		{name: "a replay older than what was applied", processed: func(base int64) int64 { return base - 60 }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, result := resultFixture(t)
			// A claim on this job key is already in the ledger and its outcome
			// reached the database. The fake's Record applies the ledger's own
			// rule, so a delivery that is not newer is refused the claim.
			claim(fixture, result.JobKey, time.Unix(result.ProcessedAt, 0).UTC(), true)
			result.ProcessedAt = test.processed(result.ProcessedAt)

			if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
				t.Fatalf("ApplyResult: %v — a duplicate is acknowledged, not refused", err)
			}

			if fixture.faces.ReplaceCalls != 0 {
				t.Error("a duplicate delivery rewrote the matches")
			}
			if len(fixture.photos.Completed) != 0 {
				t.Error("a duplicate delivery moved the photo")
			}
			if len(fixture.results.Recorded) != 0 {
				t.Error("a duplicate delivery claimed a ledger entry")
			}
		})
	}
}

func TestApplyResultRefusesAnOlderResultThatWouldTakeAnUnappliedClaim(t *testing.T) {
	// The narrow case the ledger's guard exists for, and the one a fake written
	// from the obvious rule gets wrong: a newer result has claimed the ledger and
	// is still applying when an older one is redelivered. The claim is unapplied,
	// so a guard of "admit anything while unapplied" lets the older result in —
	// and it then overwrites the newer one's matches, rolling the photo back.
	fixture, _, _, result := resultFixture(t)
	// Claimed and never applied, which is the state a crashed attempt leaves.
	claim(fixture, result.JobKey, time.Unix(result.ProcessedAt, 0).UTC(), false)
	// A second earlier than the claim already sitting in the ledger.
	result.ProcessedAt -= 60

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult: %v", err)
	}

	if fixture.faces.ReplaceCalls != 0 {
		t.Error("an older result overwrote a newer one's matches")
	}
	if len(fixture.photos.Completed) != 0 {
		t.Error("an older result moved the photo")
	}
	if len(fixture.results.Applied) != 0 {
		t.Error("an older result marked the claim applied")
	}
}

func TestApplyResultRetriesItsOwnUnappliedClaim(t *testing.T) {
	// The other half of the same rule: the *same* result redelivered after a
	// failed attempt must land, or a crashed apply would strand the photo.
	fixture, _, _, result := resultFixture(t)
	// The key's own claim, unapplied: the same delivery coming back after a
	// crashed attempt.
	claim(fixture, result.JobKey, time.Unix(result.ProcessedAt, 0).UTC(), false)

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult: %v", err)
	}

	if fixture.faces.ReplaceCalls != 1 {
		t.Errorf("ReplaceMatches called %d times, want 1 — a retry of an unapplied claim must land", fixture.faces.ReplaceCalls)
	}
}

func TestApplyResultAppliesANewerReprocess(t *testing.T) {
	// A reprocessed photo keeps the same job key by design, so a "have I seen
	// this key" check would refuse exactly the result that should be applied.
	fixture, _, _, result := resultFixture(t)
	// An older claim, already applied: a redelivery newer than it is a straight
	// reprocess rather than a duplicate.
	claim(fixture, result.JobKey, time.Unix(result.ProcessedAt-60, 0).UTC(), true)

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult: %v", err)
	}

	if fixture.faces.ReplaceCalls != 1 {
		t.Errorf("ReplaceMatches called %d times, want 1", fixture.faces.ReplaceCalls)
	}
	if len(fixture.photos.Completed) != 1 {
		t.Error("a newer reprocess did not move the photo")
	}
}

func TestApplyResultLeavesTransientFailuresForRedelivery(t *testing.T) {
	// The polarity matters more than the value: a plain error tells the queue
	// the work might succeed later, and the message must survive to be retried.
	tests := []struct {
		name   string
		mutate func(*applyFixture)
	}{
		{name: "claiming the result in the ledger fails", mutate: func(f *applyFixture) { f.results.RecordErr = errors.New("connection refused") }},
		{name: "writing the matches fails", mutate: func(f *applyFixture) { f.faces.ReplaceErr = errors.New("connection refused") }},
		{name: "moving the photo fails", mutate: func(f *applyFixture) { f.photos.MarkErr = errors.New("connection refused") }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, _, _, result := resultFixture(t)
			test.mutate(fixture)

			err := fixture.svc.ApplyResult(context.Background(), result)
			if err == nil {
				t.Fatal("ApplyResult returned nil, want an error")
			}

			var refusal *contract.Error
			if errors.As(err, &refusal) && refusal.Permanent {
				t.Fatalf("error %v is marked permanent, so a retryable failure would be dropped", err)
			}
		})
	}
}

// TestApplyResultSucceedsWhenOnlyTheLedgerMarkerFails covers the one write in
// the sequence whose failure is not the caller's problem.
//
// By the time the marker is written the outcome is already durable and the
// writes behind it are idempotent, so what a failure here leaves is work that
// succeeded and a message that should be acknowledged. Returning the error
// instead would have the queue redeliver a result that has been applied, and
// the only thing that would come of it is a second application of writes that
// were built to survive one.
//
// This is also the behaviour the doc comment used to describe as withdrawing
// the claim, a step the code no longer performs: the claim stays, unapplied,
// and that is what admits the retry.
func TestApplyResultSucceedsWhenOnlyTheLedgerMarkerFails(t *testing.T) {
	fixture, _, photoID, result := resultFixture(t)
	fixture.results.MarkErr = errors.New("connection refused")

	if err := fixture.svc.ApplyResult(context.Background(), result); err != nil {
		t.Fatalf("ApplyResult = %v, want nil: the outcome landed, so only its marker is missing", err)
	}

	// The outcome is the part that must have survived, because the
	// acknowledgement this nil return becomes cannot be taken back.
	if len(fixture.photos.Completed) != 1 || fixture.photos.Completed[0] != photoID {
		t.Errorf("completed = %v, want [%s]", fixture.photos.Completed, photoID)
	}
	if len(fixture.faces.Replaced) != 2 {
		t.Errorf("stored %d matches, want 2", len(fixture.faces.Replaced))
	}
	// And the ledger is left unmarked, which is the state a redelivery is
	// admitted from. A marker written over a refused one would tell the next
	// delivery the work was done when the write that says so never happened.
	if len(fixture.results.Applied) != 0 {
		t.Errorf("the ledger marked %v applied, but the marker write was refused", fixture.results.Applied)
	}
}
