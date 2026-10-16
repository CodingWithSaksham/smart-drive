package service_test

import (
	"context"
	"errors"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"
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
	fixture.photos.Stale = photos
	return fixture
}

// reconcileFixtureTicking is reconcileFixture with the sweeper's interval turned
// down, so a test can watch ticks happen rather than wait minutes for one.
func reconcileFixtureTicking(interval time.Duration, photos ...models.Photo) *applyFixture {
	settings := testutil.EventsSettings()
	settings.ReconcileInterval = interval

	fixture := newApplyFixtureWith(settings)
	fixture.photos.Stale = photos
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

	if len(fixture.jobs.Published) != 1 {
		t.Fatalf("published %d jobs, want 1", len(fixture.jobs.Published))
	}
	job := fixture.jobs.Published[0]
	if job.PhotoID != photo.ID || job.EventID != photo.EventID {
		t.Errorf("job names photo %s of event %s, want %s of %s", job.PhotoID, job.EventID, photo.ID, photo.EventID)
	}
	// The type the body declares. The job queue carries the peer's scan request
	// too, so a job published without this one is refused at the far end of the
	// queue and the photo is never processed.
	if job.MessageType != contract.MessageTypeJob {
		t.Errorf("job message type = %q, want %q", job.MessageType, contract.MessageTypeJob)
	}
	// The same key the confirmation would have used. A job that did reach the
	// queue is then acknowledged by the peer rather than processed twice, which
	// is what makes an unpublishable failure safe to retry.
	if job.JobKey != photo.JobKey {
		t.Errorf("job key = %q, want the stable %q", job.JobKey, photo.JobKey)
	}

	if len(fixture.photos.Queued) != 1 || fixture.photos.Queued[0] != photo.ID {
		t.Errorf("queued = %v, want [%s]", fixture.photos.Queued, photo.ID)
	}

	// Bounded, because this goroutine outlives every request: a bucket that
	// accepts a connection and then stalls would block the sweeper for good and
	// no later tick would run.
	if !fixture.blobs.StatHadDeadline {
		t.Error("the sweeper's storage call carried no deadline, so one stall would end it for the life of the process")
	}
	// And the query that found the photo, for the same reason: the sweeper's own
	// context is the process's, so a query that stops making progress would end
	// the sweeper rather than one pass.
	if !fixture.photos.StaleHadDeadline {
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
	if len(fixture.photos.StaleStatuses) != 1 {
		t.Fatalf("swept %v, want exactly one status", fixture.photos.StaleStatuses)
	}
	if fixture.photos.StaleStatuses[0] != models.PhotoStatusUploaded {
		t.Errorf("swept %v, want only uploaded", fixture.photos.StaleStatuses)
	}
	if fixture.photos.StaleCutoff.IsZero() {
		t.Error("the sweep used no cut-off, so it would race the request about to do the work")
	}
	if !fixture.photos.StaleCutoff.Before(time.Now()) {
		t.Error("the cut-off is in the future, so nothing is ever old enough to sweep")
	}
}

func TestReconcileFailsAPhotoWhoseObjectIsGone(t *testing.T) {
	// Queueing work for an object that is not there only moves the discovery:
	// the peer would fetch, fail, and report a terminal failure. Recording it
	// here says what actually happened.
	photo := stuckPhoto()
	fixture := reconcileFixture(photo)
	fixture.blobs.StatErr = interfaces.ErrObjectNotFound

	recovered, err := fixture.svc.ReconcileOnce(context.Background())
	if err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}
	if recovered != 0 {
		t.Errorf("recovered %d photos, want 0", recovered)
	}
	if len(fixture.jobs.Published) != 0 {
		t.Errorf("published a job for a photo with no object: %v", fixture.jobs.Published)
	}
	if reason := fixture.photos.Failed[photo.ID]; reason != "object_missing" {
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
	fixture.jobs.ErrOnCall = func(int) error {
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
	if len(fixture.jobs.Published) != 2 {
		t.Fatalf("publish attempted %d times, want 2", len(fixture.jobs.Published))
	}
}

func TestReconcileReportsAFailedSweep(t *testing.T) {
	// A pass that cannot even read the work queue is an error, so the caller can
	// log it rather than treating an empty pass as "nothing to do".
	fixture := reconcileFixture()
	fixture.photos.StaleErr = errors.New("connection refused")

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
	if len(fixture.jobs.Published) != 0 {
		t.Errorf("published %v after cancellation", fixture.jobs.Published)
	}
}

// TestStartReconcilerStopsWhenItsContextIsCancelled covers the goroutine that
// outlives every request.
//
// It is stopped by the same context the server is, so a shutdown takes it with
// it rather than leaving a ticker running against a closed database pool.
//
// It is synchronised with rather than slept at. A cancellation can land while a
// pass is already past its per-photo ctx check — that check runs before each
// photo, not during the work one photo's sweep does — and the publish it was in
// the middle of then completes whatever the context says. Reading a publish
// count at the end of a fixed window counts that straggler if the goroutine is
// descheduled past the end of it, so a correct sweeper fails on a loaded host:
// the window has to cover the race instead of being closed on the state it raced
// with. Here the sweeper parks itself inside its first publish, which is that
// state reached by construction rather than by luck, and is cancelled there.
//
// The interval is turned down so that a sweeper which ignores the cancellation
// reaches its next publish within the window below rather than minutes later. At
// the real interval, a sweeper that never started and one that ignored its
// context both look exactly like a sweeper that stopped.
//
// What it cannot pin: a goroutine that stops doing work but never returns. With
// the per-photo ctx check in place, a pass started after the cancellation
// returns before it reaches the queue, so a sweeper that goes on ticking leaves
// nothing behind for a test to read — that is a goroutine leaked onto a closed
// database pool rather than a further sweep, and what fails below is the
// further sweep.
func TestStartReconcilerStopsWhenItsContextIsCancelled(t *testing.T) {
	// Two stuck photos: the first is the work the in-flight pass has already
	// started, the second is the work a cancellation landing mid-pass has to stop
	// it from starting.
	fixture := reconcileFixtureTicking(5*time.Millisecond, stuckPhoto(), stuckPhoto())

	// Counted on the publishing goroutine: reading the slice it appends to while
	// it runs is a data race, and the race detector is right to say so.
	var publishes atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})
	fixture.jobs.OnPublish = func() {
		if publishes.Add(1) == 1 {
			// Parked inside the publish, past that photo's ctx check. This is
			// the one publish a cancellation cannot prevent, and counting it
			// before the cancellation is what leaves every later publish
			// attributable to the cancellation.
			close(inFlight)
			<-release
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	join := fixture.svc.StartReconciler(ctx)

	// Waited for, not assumed: a sweeper that never started would otherwise pass
	// this test by never publishing anything.
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("the sweeper never published, so this test would not notice one that never stops")
	}

	cancel()
	close(release)

	// The in-flight pass's own publish is counted, so every publish from here on
	// is a sweep the cancellation should have stopped: either the same pass going
	// on to its next photo or the goroutine starting another pass. A sweeper that
	// is still going reaches one within a tick — five milliseconds — and the
	// window is fifty of them.
	settle := time.Now().Add(250 * time.Millisecond)
	for time.Now().Before(settle) {
		if got := publishes.Load(); got > 1 {
			t.Fatalf("the sweeper kept sweeping after its context was cancelled: published %d jobs, want only the one it was in the middle of", got)
		}
		time.Sleep(time.Millisecond)
	}

	// Joined after the sample above rather than before it, and returned rather
	// than deferred: the stop this asserts is a return from the goroutine, and a
	// sweeper that ignored the cancellation would otherwise leave this test
	// waiting on a handle that never returns — a hung test rather than the failure
	// that names the bug it is checking for.
	join()
}

// TestStartReconcilerStartsNoPassAfterItsContextIsCancelled covers the pass a
// shutdown must not start, which the test above cannot see.
//
// A tick buffered while the sweeper was busy is the input the `ctx.Done` arm does
// not win on its own: with both arms ready the runtime picks between them at
// random, so a sweep the cancellation should have stopped is started anyway.
// That pass leaves nothing else behind — it lists the stale photos, fails its own
// per-photo check and queues nothing — so the query is the observable, and the
// fake counts it.
//
// One round of this is a coin flip, which is how the bug outlived the test above:
// a run that beats the odds looks exactly like a sweeper that stopped. Rounds are
// what make that luck untenable — a sweeper that starts the pass at random has to
// win the flip in every round, 2^rounds against — while a sweeper that never
// starts one passes every round. They are also why the count is read after the
// join: it is written on the sweeper's goroutine, and reading it while that
// goroutine could still be sweeping is a data race.
func TestStartReconcilerStartsNoPassAfterItsContextIsCancelled(t *testing.T) {
	// Enough rounds that a bug the runtime hides half the time cannot pass, and no
	// more: each round costs one tick's worth of parking.
	const rounds = 32

	for round := range rounds {
		fixture := reconcileFixtureTicking(2*time.Millisecond, stuckPhoto())

		inPass := make(chan struct{})
		release := make(chan struct{})
		var publishes atomic.Int32
		fixture.jobs.OnPublish = func() {
			if publishes.Add(1) == 1 {
				// Parked inside the first pass, which is what keeps the sweeper
				// somewhere other than its select while the tick below arrives.
				close(inPass)
				<-release
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		join := fixture.svc.StartReconciler(ctx)

		// Waited for, not assumed: a sweeper that never reached a pass has no tick
		// buffered to race its cancellation with, and would let a broken select
		// look like a correct stop.
		select {
		case <-inPass:
		case <-time.After(2 * time.Second):
			cancel()
			close(release)
			t.Fatalf("round %d: the sweeper never started a pass, so this test would not notice one started after the cancellation", round)
		}

		// The sweeper is parked inside its pass and not reading its ticker, so a
		// tick lands in the ticker's one-slot buffer and waits there. Ten ticks'
		// worth of margin, because the round is only about the tick that is already
		// buffered when the cancellation arrives.
		time.Sleep(20 * time.Millisecond)
		cancel()
		close(release)

		// Joined with a deadline rather than waited on directly: a sweeper that
		// never comes back is a result this test has to report, and waiting on the
		// handle is how a test hangs instead.
		joined := make(chan struct{})
		go func() {
			join()
			close(joined)
		}()
		select {
		case <-joined:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: the sweeper never returned after its context was cancelled", round)
		}

		if got := fixture.photos.StaleCalls.Load(); got != 1 {
			t.Fatalf("round %d: the sweeper queried the stale photos %d times, want only the pass it was already in: it started a pass with its context already cancelled", round, got)
		}
	}
}

// TestStartReconcilerReturnsOnTheCancellationRatherThanOnItsNextTick covers the
// arm the fix above leans on: the return that does not wait for a tick.
//
// The interval is what it is because a sweep is rare — five minutes — and the
// join handle is what a shutdown waits on, so a loop that only looks at its
// context when a tick arrives holds the shutdown for up to one whole interval,
// in the one sequence whose job is to close the pool this loop queries. The hour
// below is the assertion rather than the setup: nothing that lands inside the
// deadline can be a tick.
func TestStartReconcilerReturnsOnTheCancellationRatherThanOnItsNextTick(t *testing.T) {
	fixture := reconcileFixtureTicking(time.Hour, stuckPhoto())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joined := make(chan struct{})
	join := fixture.svc.StartReconciler(ctx)
	go func() {
		join()
		close(joined)
	}()

	// Checked before the cancellation, so that the return below is attributable to
	// it: a loop that returned early would satisfy that deadline without having
	// noticed anything, and the sweeper has nothing to do here — no tick is due
	// for an hour.
	select {
	case <-joined:
		t.Fatal("the join handle returned with the context still alive, so the wait below would not be about the cancellation")
	case <-time.After(50 * time.Millisecond):
	}

	// Cancelled with the sweeper where a shutdown finds it: waiting on its select.
	cancel()

	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("the sweeper did not return on the cancellation: it is waiting for a tick that is an hour away, and a shutdown waits with it")
	}

	if got := fixture.photos.StaleCalls.Load(); got != 0 {
		t.Errorf("the sweeper started %d passes with no tick due, want none", got)
	}
}

// TestTheReconcilersJoinHandleWaitsForThePassItInterrupted covers the handle
// StartReconciler returns, which is how the process that starts this loop closes
// the database pool without closing it under a running pass.
//
// The sweeper is parked inside its first publish — a pass that has already
// started — which is the state a shutdown has to wait out, and the fake ignores
// its context while parked, which is what the real ones do for as long as they
// are inside a call. So the handle must not return until that pass is done: a
// handle that returns on the cancellation alone is one whose caller closes the
// pool this pass is still querying, and the failure it then reads is a database
// that has gone away rather than the pass it interrupted.
func TestTheReconcilersJoinHandleWaitsForThePassItInterrupted(t *testing.T) {
	fixture := reconcileFixtureTicking(5*time.Millisecond, stuckPhoto(), stuckPhoto())

	var publishes atomic.Int32
	inFlight := make(chan struct{})
	release := make(chan struct{})
	fixture.jobs.OnPublish = func() {
		if publishes.Add(1) == 1 {
			close(inFlight)
			<-release
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joined := make(chan struct{})
	join := fixture.svc.StartReconciler(ctx)
	go func() {
		join()
		close(joined)
	}()

	// Waited for, not assumed: a sweeper that never started would otherwise let a
	// handle that waits for nothing look like one that waits for the loop.
	select {
	case <-inFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("the sweeper never published, so this test would not notice a handle that never waits")
	}

	select {
	case <-joined:
		t.Fatal("the join handle returned while the sweeper was still in the middle of a pass")
	case <-time.After(50 * time.Millisecond):
	}

	cancel()

	// Still parked, now with a cancelled context. This is the assertion the real
	// ordering rests on: the wait is for the pass to finish, not for the
	// cancellation to reach it.
	select {
	case <-joined:
		t.Fatal("the join handle returned on the cancellation alone, with the pass that cancellation interrupted still running")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)

	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("the join handle never returned after the interrupted pass finished")
	}
}
