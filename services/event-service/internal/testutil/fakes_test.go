package testutil_test

import (
	"context"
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
