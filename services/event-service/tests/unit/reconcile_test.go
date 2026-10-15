package unit_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/google/uuid"
)

// stuckPhoto is a photo a failed publish left behind: the object is stored and
// the row is committed, and nothing ever queued it.
func stuckPhoto() models.Photo {
	photoID := uuid.New()
	eventID := uuid.New()

	return models.Photo{
		ID:        photoID,
		EventID:   eventID,
		Bucket:    "test-bucket",
		ObjectKey: "events/" + eventID.String() + "/" + photoID.String() + ".jpg",
		JobKey:    contract.JobKey(eventID, photoID),
		Status:    models.PhotoStatusUploaded,
	}
}

func reconcileFixture(photos ...models.Photo) *applyFixture {
	fixture := newApplyFixture()
	fixture.photos.stale = photos
	return fixture
}

// reconcileFixtureTicking is reconcileFixture with the sweeper's interval turned
// down, so a test can watch ticks happen rather than wait minutes for one.
func reconcileFixtureTicking(interval time.Duration, photos ...models.Photo) *applyFixture {
	settings := eventsSettings()
	settings.ReconcileInterval = interval

	fixture := newApplyFixtureWith(settings)
	fixture.photos.stale = photos
	return fixture
}

func TestReconcileRepublishesAPhotoLeftUnqueued(t *testing.T) {
	photo := stuckPhoto()
	fixture := reconcileFixture(photo)

	recovered, err := fixture.svc.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("recovered %d photos, want 1", recovered)
	}

	if len(fixture.jobs.publish) != 1 {
		t.Fatalf("published %d jobs, want 1", len(fixture.jobs.publish))
	}
	job := fixture.jobs.publish[0]
	if job.PhotoID != photo.ID || job.EventID != photo.EventID {
		t.Errorf("job names photo %s of event %s, want %s of %s", job.PhotoID, job.EventID, photo.ID, photo.EventID)
	}
	// The same key the confirmation would have used. A job that did reach the
	// queue is then acknowledged by the peer rather than processed twice, which
	// is what makes an unpublishable failure safe to retry.
	if job.JobKey != photo.JobKey {
		t.Errorf("job key = %q, want the stable %q", job.JobKey, photo.JobKey)
	}

	if len(fixture.photos.queued) != 1 || fixture.photos.queued[0] != photo.ID {
		t.Errorf("queued = %v, want [%s]", fixture.photos.queued, photo.ID)
	}

	// Bounded, because this goroutine outlives every request: a bucket that
	// accepts a connection and then stalls would block the sweeper for good and
	// no later tick would run.
	if !fixture.blobs.statHadDeadline {
		t.Error("the sweeper's storage call carried no deadline, so one stall would end it for the life of the process")
	}
	// And the query that found the photo, for the same reason: the sweeper's own
	// context is the process's, so a query that stops making progress would end
	// the sweeper rather than one pass.
	if !fixture.photos.staleHadDeadline {
		t.Error("the sweeper's own query carried no deadline, so one stall would end it for the life of the process")
	}
}

func TestReconcileOnlyLooksAtPhotosThatWereNeverQueued(t *testing.T) {
	fixture := reconcileFixture(stuckPhoto())

	if _, err := fixture.svc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	// Sweeping `queued` would spend a request per photo for nothing: the peer
	// acknowledges a job key it has already recorded, so a second copy of a job
	// it already ran produces no second result.
	if len(fixture.photos.staleStatuses) != 1 {
		t.Fatalf("swept %v, want exactly one status", fixture.photos.staleStatuses)
	}
	if fixture.photos.staleStatuses[0] != models.PhotoStatusUploaded {
		t.Errorf("swept %v, want only uploaded", fixture.photos.staleStatuses)
	}
	if fixture.photos.staleCutoff.IsZero() {
		t.Error("the sweep used no cut-off, so it would race the request about to do the work")
	}
	if !fixture.photos.staleCutoff.Before(time.Now()) {
		t.Error("the cut-off is in the future, so nothing is ever old enough to sweep")
	}
}

func TestReconcileFailsAPhotoWhoseObjectIsGone(t *testing.T) {
	// Queueing work for an object that is not there only moves the discovery:
	// the peer would fetch, fail, and report a terminal failure. Recording it
	// here says what actually happened.
	photo := stuckPhoto()
	fixture := reconcileFixture(photo)
	fixture.blobs.statErr = interfaces.ErrObjectNotFound

	recovered, err := fixture.svc.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if recovered != 0 {
		t.Errorf("recovered %d photos, want 0", recovered)
	}
	if len(fixture.jobs.publish) != 0 {
		t.Errorf("published a job for a photo with no object: %v", fixture.jobs.publish)
	}
	if reason := fixture.photos.failed[photo.ID]; reason != "object_missing" {
		t.Errorf("failure code = %q, want object_missing", reason)
	}
}

func TestReconcileKeepsGoingWhenOnePhotoFails(t *testing.T) {
	first := stuckPhoto()
	second := stuckPhoto()
	fixture := reconcileFixture(first, second)

	// The first publish fails; the second must still be attempted, because one
	// bad photo is not a reason to leave the rest unqueued until the next tick.
	var calls int
	fixture.jobs.errOnCall = func(int) error {
		calls++
		if calls == 1 {
			return errors.New("the queue is unreachable")
		}
		return nil
	}

	recovered, err := fixture.svc.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if recovered != 1 {
		t.Errorf("recovered %d photos, want 1", recovered)
	}
	if len(fixture.jobs.publish) != 2 {
		t.Fatalf("publish attempted %d times, want 2", len(fixture.jobs.publish))
	}
}

func TestReconcileReportsAFailedSweep(t *testing.T) {
	// A pass that cannot even read the work queue is an error, so the caller can
	// log it rather than treating an empty pass as "nothing to do".
	fixture := reconcileFixture()
	fixture.photos.staleErr = errors.New("connection refused")

	if _, err := fixture.svc.ReconcileOnce(context.Background()); err == nil {
		t.Fatal("a sweep that could not list its work returned no error")
	}
}

func TestReconcileStopsWhenTheContextIsCancelled(t *testing.T) {
	fixture := reconcileFixture(stuckPhoto(), stuckPhoto())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	recovered, err := fixture.svc.ReconcileOnce(ctx)
	if err == nil {
		t.Fatal("a cancelled sweep returned no error")
	}
	if recovered != 0 {
		t.Errorf("recovered %d photos after cancellation, want 0", recovered)
	}
	if len(fixture.jobs.publish) != 0 {
		t.Errorf("published %v after cancellation", fixture.jobs.publish)
	}
}

// TestStartReconcilerStopsWhenItsContextIsCancelled covers the goroutine that
// outlives every request.
//
// It is stopped by the same context the server is, so a shutdown takes it with
// it rather than leaving a ticker running against a closed database pool.
//
// The interval is turned down and the test waits for a pass to land first. At
// the real interval the first tick is minutes away, so a sweeper that never
// started and one that ignored its context both look exactly like a sweeper that
// stopped: the test passed with the goroutine deleted, and it passed with the
// ctx.Done arm deleted.
func TestStartReconcilerStopsWhenItsContextIsCancelled(t *testing.T) {
	fixture := reconcileFixtureTicking(5*time.Millisecond, stuckPhoto())

	// Counted on the publishing goroutine: reading the slice it appends to while
	// it runs is a data race, and the race detector is right to say so.
	var passes atomic.Int32
	fixture.jobs.onPublish = func() { passes.Add(1) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture.svc.StartReconciler(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for passes.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if passes.Load() == 0 {
		t.Fatal("the sweeper never ran a pass, so this test would not notice one that never stops")
	}

	cancel()

	// Two windows rather than one sleep: a ticker still running at five
	// milliseconds would add a pass to the second window every time.
	time.Sleep(50 * time.Millisecond)
	settled := passes.Load()
	time.Sleep(50 * time.Millisecond)

	if got := passes.Load(); got != settled {
		t.Errorf("the sweeper ran %d more passes after its context was cancelled", got-settled)
	}
}
