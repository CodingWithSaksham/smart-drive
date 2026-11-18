package testutil_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

// TestFindByJobKeyReportsAMissingRowFromAFreshFake pins the pair the lookup is
// allowed to return.
//
// A fake configured with no photo used to answer (nil, nil). The repository
// cannot: a key nothing knows is gorm.ErrRecordNotFound, which it maps to
// interfaces.ErrPhotoNotFound. The pair matters because the caller checks only
// the error and then reads the photo, so the fake did not return an odd value —
// it crashed the code under test.
func TestFindByJobKeyReportsAMissingRowFromAFreshFake(t *testing.T) {
	photo, err := (&testutil.FakePhotos{}).FindByJobKey(context.Background(), "no-such-key")

	if !errors.Is(err, interfaces.ErrPhotoNotFound) {
		t.Errorf("error = %v, want %v — the repository reports a missing row, and (nil, nil) is not a pair it can produce", err, interfaces.ErrPhotoNotFound)
	}
	if photo != nil {
		t.Errorf("photo = %+v, want nil alongside the not-found", photo)
	}
}

// TestApplyResultOverAFreshFakeDoesNotPanic is the same defect seen from where
// it hurt.
//
// ApplyResult correlates a result with a photo and then cross-checks the
// identifiers, reading the photo it asked for. With (nil, nil) from the lookup
// it went straight to that read, so a result naming a job this service has no
// row for — exactly what a redelivery after a delete looks like — took the
// consumer down instead of being refused.
func TestApplyResultOverAFreshFakeDoesNotPanic(t *testing.T) {
	eventID, photoID := uuid.New(), uuid.New()

	svc, err := service.NewEventService(
		&testutil.FakeEvents{}, &testutil.FakePhotos{}, &testutil.FakeFaces{},
		&testutil.FakeResults{}, &testutil.FakeBlobs{}, &testutil.FakeJobs{},
		testutil.EventsSettings(),
	)
	if err != nil {
		t.Fatalf("build the service over fakes: %v", err)
	}

	err = svc.ApplyResult(context.Background(), contract.Result{
		SchemaVersion: contract.SchemaVersion,
		JobKey:        contract.JobKey(eventID, photoID),
		EventID:       eventID,
		PhotoID:       photoID,
		Status:        contract.StatusCompleted,
		ProcessedAt:   time.Now().Unix(),
	})

	var refusal *contract.Error
	if !errors.As(err, &refusal) {
		t.Fatalf("ApplyResult = %v (%T), want a permanent refusal for a job key nothing knows", err, err)
	}
	if refusal.Code != "unknown_job_key" {
		t.Errorf("refusal code = %q, want %q", refusal.Code, "unknown_job_key")
	}
	if !refusal.Permanent {
		t.Error("the refusal is not marked permanent, so a redelivery of an unresolvable job would cycle forever")
	}
}

// TestTheMutatorsRefuseALifecycleMoveTheRepositoryWouldRefuse covers the guard
// the fake's writes were missing.
//
// The repository puts the transition table in the UPDATE's WHERE clause:
// `status IN ?` over the states the move is legal from, and ErrIllegalTransition
// when nothing matched. A double that applied the change regardless is strictly
// more permissive than the thing it stands in for, and a test asserting a
// recovery through it asserts something Postgres would have refused — which is
// the one failure mode a stand-in must not have, since the guard is usually
// what is being tested.
func TestTheMutatorsRefuseALifecycleMoveTheRepositoryWouldRefuse(t *testing.T) {
	photoID := uuid.New()

	tests := []struct {
		name    string
		from    models.PhotoStatus
		write   func(*testutil.FakePhotos) error
		wantErr bool
		// want is the row's status after the call, spelled out per case rather
		// than derived: an idempotent move is legal and leaves the row where it
		// was, so "the status changed" is not the test.
		want models.PhotoStatus
	}{
		{
			// The reconciler's case. A completed photo is terminal, so a sweeper
			// that somehow reached one has to be told, not humoured.
			name:    "a completed photo cannot be queued again",
			from:    models.PhotoStatusCompleted,
			write:   func(f *testutil.FakePhotos) error { return f.MarkQueued(context.Background(), photoID) },
			wantErr: true,
			want:    models.PhotoStatusCompleted,
		},
		{
			name:    "a failed photo cannot be completed",
			from:    models.PhotoStatusFailed,
			write:   func(f *testutil.FakePhotos) error { return f.MarkCompleted(context.Background(), photoID, 2) },
			wantErr: true,
			want:    models.PhotoStatusFailed,
		},
		{
			name:    "a completed photo cannot be failed",
			from:    models.PhotoStatusCompleted,
			write:   func(f *testutil.FakePhotos) error { return f.MarkFailed(context.Background(), photoID, "boom") },
			wantErr: true,
			want:    models.PhotoStatusCompleted,
		},
		{
			name:    "a pending photo cannot be queued without being uploaded first",
			from:    models.PhotoStatusPending,
			write:   func(f *testutil.FakePhotos) error { return f.MarkQueued(context.Background(), photoID) },
			wantErr: true,
			want:    models.PhotoStatusPending,
		},
		{
			// The other half, and the reason the guard cannot be a plain "has
			// this row moved already" check: a move to the state a row is
			// already in is legal, because both the publisher and the reconciler
			// re-run on rows that are where they want them.
			name:    "a queued photo can be queued again",
			from:    models.PhotoStatusQueued,
			write:   func(f *testutil.FakePhotos) error { return f.MarkQueued(context.Background(), photoID) },
			wantErr: false,
			want:    models.PhotoStatusQueued,
		},
		{
			name:    "an uploaded photo can be queued",
			from:    models.PhotoStatusUploaded,
			write:   func(f *testutil.FakePhotos) error { return f.MarkQueued(context.Background(), photoID) },
			wantErr: false,
			want:    models.PhotoStatusQueued,
		},
		{
			// The states a lifecycle-in-progress row carries on the way to a
			// result, which the fake has to move through as the service does.
			name:    "an uploaded photo can be completed without being queued",
			from:    models.PhotoStatusUploaded,
			write:   func(f *testutil.FakePhotos) error { return f.MarkCompleted(context.Background(), photoID, 2) },
			wantErr: false,
			want:    models.PhotoStatusCompleted,
		},
		{
			name: "a queued photo can be failed",
			from: models.PhotoStatusQueued,
			write: func(f *testutil.FakePhotos) error {
				return f.MarkFailed(context.Background(), photoID, "undecodable_image")
			},
			wantErr: false,
			want:    models.PhotoStatusFailed,
		},
		{
			name:    "a pending photo can be failed",
			from:    models.PhotoStatusPending,
			write:   func(f *testutil.FakePhotos) error { return f.MarkFailed(context.Background(), photoID, "too_large") },
			wantErr: false,
			want:    models.PhotoStatusFailed,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &testutil.FakePhotos{
				Photo: &models.Photo{ID: photoID, Status: test.from},
			}

			err := test.write(fake)

			if test.wantErr && !errors.Is(err, interfaces.ErrIllegalTransition) {
				t.Fatalf("error = %v, want %v", err, interfaces.ErrIllegalTransition)
			}
			if !test.wantErr && err != nil {
				t.Fatalf("error = %v, want nil for a move the table allows", err)
			}
			// The row's status is the assertion in both directions: a refused
			// write has to leave the row alone — that is what putting the guard
			// in the WHERE clause buys — and an allowed one has to have landed,
			// or the service would read back the state from before it.
			if fake.Photo.Status != test.want {
				t.Errorf("status = %q, want %q", fake.Photo.Status, test.want)
			}
		})
	}
}

// TestListStaleAppliesTheClausesTheQueryDoes covers the sweeper's work queue.
//
// The repository filters it three ways — `status IN ?`, `updated_at < ?` and
// LIMIT — and the fake recorded two of them and then returned everything it had
// been handed. A test could therefore hand the sweeper a row it would never see,
// or turn the batch bound down to zero, and assert a pass the real query does
// not perform. The limit is the one that hides best: a sweeper with no bound
// looks exactly like a sweeper with one until the backlog is bigger than the
// bound.
func TestListStaleAppliesTheClausesTheQueryDoes(t *testing.T) {
	cutoff := time.Now()

	old := func(status models.PhotoStatus) models.Photo {
		return models.Photo{ID: uuid.New(), Status: status, UpdatedAt: cutoff.Add(-time.Hour)}
	}
	fresh := func(status models.PhotoStatus) models.Photo {
		return models.Photo{ID: uuid.New(), Status: status, UpdatedAt: cutoff.Add(time.Hour)}
	}

	first, second := old(models.PhotoStatusUploaded), old(models.PhotoStatusUploaded)
	completed := old(models.PhotoStatusCompleted)
	tooNew := fresh(models.PhotoStatusUploaded)

	// Distinct ages, for the one case where the order the rows come back in is
	// itself the assertion.
	aged := func(age time.Duration) models.Photo {
		return models.Photo{ID: uuid.New(), Status: models.PhotoStatusUploaded, UpdatedAt: cutoff.Add(-age)}
	}
	oldest, middle, newest := aged(3*time.Hour), aged(2*time.Hour), aged(time.Hour)

	tests := []struct {
		name     string
		stale    []models.Photo
		limit    int
		wantRows []models.Photo
	}{
		{
			// The scenario the missing filter allowed: a reconciler test handing
			// the sweeper a completed row and asserting it was recovered. The
			// row is first so a filter that merely sorted or truncated would not
			// pass in its place.
			name:     "a status the caller did not ask for is not returned",
			stale:    []models.Photo{completed, first, second},
			limit:    100,
			wantRows: []models.Photo{first, second},
		},
		{
			name:     "a row that is not old enough is not returned",
			stale:    []models.Photo{tooNew, first},
			limit:    100,
			wantRows: []models.Photo{first},
		},
		{
			// A row the filter would reject is in the middle, so the bound
			// cannot pass by counting off the end of the list: a second
			// eligible row sits past it and is simply not reached.
			name:     "the batch bound bounds the batch",
			stale:    []models.Photo{first, completed, second},
			limit:    1,
			wantRows: []models.Photo{first},
		},
		{
			// `ORDER BY updated_at` and the limit are one clause in practice,
			// not two: the bound takes the *oldest* rows, which is what makes a
			// backlog drain in the order it accumulated. Configured newest-first
			// so a fake that returned the configured order would hand back the
			// row a bounded sweep never reaches.
			name:     "the bound takes the oldest rows, not the configured order",
			stale:    []models.Photo{newest, middle, oldest},
			limit:    2,
			wantRows: []models.Photo{oldest, middle},
		},
		{
			name:     "a bound of zero is a bound of zero",
			stale:    []models.Photo{first, second},
			limit:    0,
			wantRows: []models.Photo{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fake := &testutil.FakePhotos{Stale: test.stale}

			got, err := fake.ListStale(context.Background(), []models.PhotoStatus{models.PhotoStatusUploaded}, cutoff, test.limit)
			if err != nil {
				t.Fatalf("ListStale: %v", err)
			}

			if len(got) != len(test.wantRows) {
				t.Fatalf("ListStale returned %d rows, want %d: %+v", len(got), len(test.wantRows), got)
			}
			for i, want := range test.wantRows {
				if got[i].ID != want.ID {
					t.Errorf("row %d = %s, want %s", i, got[i].ID, want.ID)
				}
			}
		})
	}
}

// TestMarkFailedLeavesTheRowAloneWhenItsWriteIsRefused covers the one mutator
// that wrote before it checked.
//
// Every other mutator returns its configured error first, and the guarded UPDATE
// writes nothing at all when it fails. MarkFailed applied the change and then
// returned the error, so a row came back moved — failure code and all — from a
// write the repository would have left untouched, and a test asserting the
// state after a failed write asserted something that cannot happen.
func TestMarkFailedLeavesTheRowAloneWhenItsWriteIsRefused(t *testing.T) {
	photoID := uuid.New()
	refused := errors.New("connection refused")

	fake := &testutil.FakePhotos{
		Photo:   &models.Photo{ID: photoID, Status: models.PhotoStatusQueued},
		MarkErr: refused,
	}

	err := fake.MarkFailed(context.Background(), photoID, "object_missing")

	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want %v", err, refused)
	}
	if fake.Photo.Status != models.PhotoStatusQueued {
		t.Errorf("status = %q, want it left at %q: the write was refused, so nothing may have moved",
			fake.Photo.Status, models.PhotoStatusQueued)
	}
	if fake.Photo.FailureCode != "" {
		t.Errorf("failure code = %q, want it left empty: the write that would have set it failed", fake.Photo.FailureCode)
	}
}

// TestMarkFailedStampsTheTimeTheRowStopped covers the other half of that write.
//
// Failure is terminal — nothing moves a failed photo again — so completed_at is
// the only record of when a photo stopped being retried, and the real write
// stamps it alongside the code. Without it a caller reading the row back sees a
// failure with no time on it, which is a row the repository does not produce.
func TestMarkFailedStampsTheTimeTheRowStopped(t *testing.T) {
	photoID := uuid.New()
	fake := &testutil.FakePhotos{
		Photo: &models.Photo{ID: photoID, Status: models.PhotoStatusQueued},
	}

	if err := fake.MarkFailed(context.Background(), photoID, "undecodable_image"); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}

	if fake.Photo.CompletedAt == nil {
		t.Fatal("the row carries no completed_at, so nothing records when it stopped being retried")
	}
	if fake.Photo.FailureCode != "undecodable_image" {
		t.Errorf("failure code = %q, want %q", fake.Photo.FailureCode, "undecodable_image")
	}
}

// TestRecordKeepsOneRowPerJobKey covers the ledger's identity, which the fake
// had wrong in the one direction that hides bugs.
//
// It held a single timestamp for the whole fake — one Seen/Latest/Unapplied
// triple — while its own docstring claimed one timestamp per job key, so a
// delivery for a *second* key was refused whenever the first key had been
// applied. Postgres never refuses that: the guard hangs off the row the INSERT
// conflicted with, and a key with no row has nothing to conflict with. The
// first case is the sequence from the review — Record(job-a, 10:00),
// MarkApplied(job-a), Record(job-b, 09:00) — which lands in the table and was
// refused here.
//
// The same-key cases come with it, because fixing the per-key half must not
// quietly drop the staleness guard the fake exists to hold: the fake restates
// the repository's rule, and nothing else checks that restatement, since the
// real guard runs in Postgres and these tests never reach a database.
func TestRecordKeepsOneRowPerJobKey(t *testing.T) {
	ten := time.Date(2026, 8, 1, 10, 0, 0, 0, time.UTC)
	nine, eleven := ten.Add(-time.Hour), ten.Add(time.Hour)

	// record is one delivery, reported the way the repository reports it.
	record := func(t *testing.T, ledger *testutil.FakeResults, jobKey string, processedAt time.Time) bool {
		t.Helper()

		landed, err := ledger.Record(context.Background(), jobKey, uuid.New(), processedAt)
		if err != nil {
			t.Fatalf("Record(%s): %v", jobKey, err)
		}
		return landed
	}
	// mustRecord is a delivery the case is not about, so a setup the ledger
	// refused fails as itself rather than as the delivery under test.
	mustRecord := func(t *testing.T, ledger *testutil.FakeResults, jobKey string, processedAt time.Time) {
		t.Helper()

		if !record(t, ledger, jobKey, processedAt) {
			t.Fatalf("the setup delivery for %s was refused", jobKey)
		}
	}
	markApplied := func(t *testing.T, ledger *testutil.FakeResults, jobKey string) {
		t.Helper()

		if err := ledger.MarkApplied(context.Background(), jobKey); err != nil {
			t.Fatalf("MarkApplied(%s): %v", jobKey, err)
		}
	}

	tests := []struct {
		name string
		// deliver drives the ledger to the delivery under test and reports
		// whether that delivery landed, which is the assertion.
		deliver func(t *testing.T, ledger *testutil.FakeResults) bool
		want    bool
	}{
		{
			// The review's sequence. job-b has no row, so its claim lands
			// whatever job-a's row says — including that job-a's was applied
			// a moment earlier.
			name: "a second job key lands although the first was applied",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)
				markApplied(t, ledger, "job-a")

				return record(t, ledger, "job-b", nine)
			},
			want: true,
		},
		{
			name: "the same result delivered twice is refused",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)
				markApplied(t, ledger, "job-a")

				return record(t, ledger, "job-a", ten)
			},
			want: false,
		},
		{
			// The roll-back the guard exists to prevent: an older result must
			// not move a photo past a state it has already reached.
			name: "a replay older than the applied result is refused",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)
				markApplied(t, ledger, "job-a")

				return record(t, ledger, "job-a", nine)
			},
			want: false,
		},
		{
			// A reprocessed photo keeps its job key by design, so a plain "have
			// I seen this key" check would refuse exactly the result that should
			// be applied.
			name: "a reprocess newer than the applied result lands",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)
				markApplied(t, ledger, "job-a")

				return record(t, ledger, "job-a", eleven)
			},
			want: true,
		},
		{
			// The claim is taken before the outcome is applied, so an attempt
			// that died leaves one behind. Reading it as a duplicate would
			// strand the photo for good.
			name: "a redelivery of a claim that was never applied lands",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)

				return record(t, ledger, "job-a", ten)
			},
			want: true,
		},
		{
			// The other half of that branch, and the reason it is not "admit
			// anything while unapplied": an older result taking the unapplied
			// claim would overwrite the newer one's work.
			name: "an older result may not take a claim that was never applied",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)

				return record(t, ledger, "job-a", nine)
			},
			want: false,
		},
		{
			// The marker belongs to a claim, not to the ledger: applying one
			// key's outcome must leave every other key's claim retryable.
			name: "marking one key applied leaves another key's claim unapplied",
			deliver: func(t *testing.T, ledger *testutil.FakeResults) bool {
				t.Helper()

				mustRecord(t, ledger, "job-a", ten)
				mustRecord(t, ledger, "job-b", ten)
				markApplied(t, ledger, "job-a")

				return record(t, ledger, "job-b", ten)
			},
			want: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ledger := &testutil.FakeResults{}

			if got := test.deliver(t, ledger); got != test.want {
				t.Errorf("Record = %v, want %v", got, test.want)
			}
		})
	}
}

// TestPhotoLookupsAnswerOnlyTheKeyTheyWereAsked covers the reads that used to
// discard what they were handed and answer the row the fake held.
//
// ApplyResult correlates a result with a photo by job key, and the confirmation
// path reads a photo back by id. Both lookups answered the held row whatever
// they were asked for, so a result naming the key of a photo this service does
// not have was applied to the one it does — the identifiers still matched the
// row the fake handed over — and the real `WHERE job_key = ?` answers
// interfaces.ErrPhotoNotFound there, which the service turns into
// unknown_job_key. A service that looked a result or a photo up under the wrong
// key passed every unit test.
func TestPhotoLookupsAnswerOnlyTheKeyTheyWereAsked(t *testing.T) {
	heldID, otherID := uuid.New(), uuid.New()
	held := models.Photo{ID: heldID, JobKey: "job-held", Status: models.PhotoStatusQueued}
	other := models.Photo{ID: otherID, JobKey: "job-other", Status: models.PhotoStatusQueued}

	// Two ways of holding rows, both of which have to answer the same way: the
	// single row a test writes for the one-photo fixtures, and the rows a test
	// writes when the lookup being tested is which of them answers.
	single := func() *testutil.FakePhotos { return &testutil.FakePhotos{Photo: &held} }
	both := func() *testutil.FakePhotos {
		return &testutil.FakePhotos{Photo: &held, Photos: map[uuid.UUID]models.Photo{otherID: other}}
	}

	t.Run("a job key the fake holds is answered", func(t *testing.T) {
		photo, err := single().FindByJobKey(context.Background(), held.JobKey)
		if err != nil {
			t.Fatalf("FindByJobKey(%q): %v", held.JobKey, err)
		}
		if photo.ID != heldID {
			t.Errorf("photo = %s, want the row whose key it is, %s", photo.ID, heldID)
		}
	})

	t.Run("a job key nothing holds is not found", func(t *testing.T) {
		photo, err := single().FindByJobKey(context.Background(), other.JobKey)

		if !errors.Is(err, interfaces.ErrPhotoNotFound) {
			t.Errorf("error = %v, want %v — a key with no row is not-found, not the row that happens to be held", err, interfaces.ErrPhotoNotFound)
		}
		if photo != nil {
			t.Errorf("photo = %+v, want nil alongside the not-found", photo)
		}
	})

	t.Run("the key is what selects the row, not the order they are held in", func(t *testing.T) {
		photo, err := both().FindByJobKey(context.Background(), other.JobKey)
		if err != nil {
			t.Fatalf("FindByJobKey(%q): %v", other.JobKey, err)
		}
		if photo.ID != otherID {
			t.Errorf("photo = %s, want %s, the row that key names", photo.ID, otherID)
		}
	})

	t.Run("an id the fake holds is answered", func(t *testing.T) {
		photo, err := single().FindByID(context.Background(), heldID)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", heldID, err)
		}
		if photo.ID != heldID {
			t.Errorf("photo = %s, want %s", photo.ID, heldID)
		}
	})

	t.Run("an id nothing holds is not found", func(t *testing.T) {
		photo, err := single().FindByID(context.Background(), otherID)

		if !errors.Is(err, interfaces.ErrPhotoNotFound) {
			t.Errorf("error = %v, want %v — a deleted row and one that never existed read the same way", err, interfaces.ErrPhotoNotFound)
		}
		if photo != nil {
			t.Errorf("photo = %+v, want nil alongside the not-found", photo)
		}
	})

	t.Run("the id is what selects the row, not the order they are held in", func(t *testing.T) {
		photo, err := both().FindByID(context.Background(), otherID)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", otherID, err)
		}
		if photo.ID != otherID {
			t.Errorf("photo = %s, want %s, the row that id names", photo.ID, otherID)
		}
	})
}

// TestEventLookupsAnswerOnlyTheKeyTheyWereAsked is the same defect seen from the
// event side, where a wrong id is a status code rather than a wrong photo.
//
// GET /v1/<some other uuid> resolved to the one event the fake held and answered
// 200, where `Where("events.id = ?")` answers interfaces.ErrEventNotFound and the
// route answers 404. The existence probe beside it agrees with the read, which
// is what its own docstring claims: both resolve a row by id, so a fake that
// held one event answered for every id and a test could not tell the two apart.
func TestEventLookupsAnswerOnlyTheKeyTheyWereAsked(t *testing.T) {
	heldID, otherID := uuid.New(), uuid.New()
	held := models.Event{ID: heldID, Name: "Convocation"}
	other := models.Event{ID: otherID, Name: "Farewell"}

	single := func() *testutil.FakeEvents { return &testutil.FakeEvents{Event: &held} }
	both := func() *testutil.FakeEvents {
		return &testutil.FakeEvents{Event: &held, Events: map[uuid.UUID]models.Event{otherID: other}}
	}

	t.Run("an id the fake holds is answered", func(t *testing.T) {
		event, err := single().FindByID(context.Background(), heldID, nil)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", heldID, err)
		}
		if event.ID != heldID {
			t.Errorf("event = %s, want %s", event.ID, heldID)
		}
	})

	t.Run("an id nothing holds is not found", func(t *testing.T) {
		event, err := single().FindByID(context.Background(), otherID, nil)

		if !errors.Is(err, interfaces.ErrEventNotFound) {
			t.Errorf("error = %v, want %v — a deleted event and one that never existed read the same way", err, interfaces.ErrEventNotFound)
		}
		if event != nil {
			t.Errorf("event = %+v, want nil alongside the not-found", event)
		}
	})

	t.Run("the id is what selects the row, not the order they are held in", func(t *testing.T) {
		event, err := both().FindByID(context.Background(), otherID, nil)
		if err != nil {
			t.Fatalf("FindByID(%s): %v", otherID, err)
		}
		if event.ID != otherID {
			t.Errorf("event = %s, want %s, the row that id names", event.ID, otherID)
		}
	})

	t.Run("the existence probe answers for the same rows the read does", func(t *testing.T) {
		exists, err := both().Exists(context.Background(), otherID)
		if err != nil {
			t.Fatalf("Exists(%s): %v", otherID, err)
		}
		if !exists {
			t.Errorf("Exists(%s) = false, but the read resolves that row", otherID)
		}

		exists, err = single().Exists(context.Background(), otherID)
		if err != nil {
			t.Fatalf("Exists(%s): %v", otherID, err)
		}
		if exists {
			t.Errorf("Exists(%s) = true, and the read answers not-found for it", otherID)
		}
	})
}

// TestListingsAnswerAnEmptyPageRatherThanNil covers the one difference between
// an empty page and no page, which stays invisible until it is serialised.
//
// Every real List allocates its slice before it queries, so a listing that
// matched nothing comes back as an empty slice. The fakes returned the field
// they were configured with instead, which is nil when a test configured
// nothing — and the handler hands those rows to a response field tagged
// `json:"events"`, where a nil slice marshals to null. A page that encodes as
// null is a body the service never sends, and its client's `data.events.map`
// throws where it would have iterated nothing.
func TestListingsAnswerAnEmptyPageRatherThanNil(t *testing.T) {
	tests := []struct {
		name string
		// list is the call under test over a fake nothing was configured on,
		// which is the state a route only reading the page starts from.
		list func() (any, error)
	}{
		{
			name: "an event listing",
			list: func() (any, error) {
				return (&testutil.FakeEvents{}).List(context.Background(), "", 50, 0, nil)
			},
		},
		{
			name: "a photo listing",
			list: func() (any, error) {
				return (&testutil.FakePhotos{}).ListByEvent(context.Background(), uuid.New(), nil, 50, 0)
			},
		},
		{
			name: "a progress poll",
			list: func() (any, error) {
				return (&testutil.FakePhotos{}).ListChangedSince(context.Background(), uuid.New(), time.Now(), uuid.Nil, 50)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			rows, err := test.list()
			if err != nil {
				t.Fatalf("list: %v", err)
			}

			// Asserted through the encoding rather than as a nil check, because
			// the encoding is the consequence: [] and null are the same length
			// in Go and two different bodies on the wire.
			body, err := json.Marshal(rows)
			if err != nil {
				t.Fatalf("marshal the page: %v", err)
			}
			if string(body) != "[]" {
				t.Errorf("an empty page encodes as %s, want []", body)
			}
		})
	}
}

// TestFailPendingClaimsOnlyAPendingRowItHolds pins the guard of the real
// UPDATE, `WHERE id = ? AND status = 'pending'`: a missing row and a row that
// has moved on both change nothing, wherever the fake holds the row.
func TestFailPendingClaimsOnlyAPendingRowItHolds(t *testing.T) {
	pending := models.Photo{ID: uuid.New(), Status: models.PhotoStatusPending}
	queued := models.Photo{ID: uuid.New(), Status: models.PhotoStatusQueued}
	single := models.Photo{ID: uuid.New(), Status: models.PhotoStatusUploaded}

	photos := &testutil.FakePhotos{
		Photo:  &single,
		Photos: map[uuid.UUID]models.Photo{pending.ID: pending, queued.ID: queued},
	}

	tests := map[string]struct {
		id          uuid.UUID
		wantClaimed bool
	}{
		"a pending row in the table":   {id: pending.ID, wantClaimed: true},
		"a queued row in the table":    {id: queued.ID},
		"the single row, not pending":  {id: single.ID},
		"a row the fake does not hold": {id: uuid.New()},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			claimed, err := photos.FailPending(context.Background(), tt.id, "hash_mismatch")
			if err != nil || claimed != tt.wantClaimed {
				t.Fatalf("FailPending = %v, %v, want %v, nil", claimed, err, tt.wantClaimed)
			}
			if _, recorded := photos.Failed[tt.id]; recorded != tt.wantClaimed {
				t.Errorf("failure recorded = %v, want %v", recorded, tt.wantClaimed)
			}
		})
	}
}
