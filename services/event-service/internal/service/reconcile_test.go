package service_test

import (
	"bytes"
	"context"
	"errors"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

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

// pngHead is the start of a real PNG as the standard library's sniffer reads it,
// which is the format gate a confirmation has to pass before anything is queued.
var pngHead = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}

// confirmationFixture is one photo a client has just been handed upload URLs
// for, with a bucket that answers for the original and not for the thumbnail
// beside it — the state the confirmation path is driven from, without the HTTP
// layer in the way.
func confirmationFixture() (*applyFixture, uuid.UUID, uuid.UUID) {
	eventID := uuid.New()
	photoID := uuid.New()

	fixture := newApplyFixture()
	fixture.photos.Photo = &models.Photo{
		ID:        photoID,
		EventID:   eventID,
		Bucket:    "test-bucket",
		ObjectKey: objectkey.Original(eventID, photoID, objectkey.DefaultExtension),
		JobKey:    contract.JobKey(eventID, photoID),
		// Pending, where a client that has only been handed its upload URLs leaves
		// the row. The confirmation's first write is guarded on this state, so a
		// row left unset would send it down the retry path instead.
		Status: models.PhotoStatusPending,
	}
	fixture.blobs.StatSize = 1024
	fixture.blobs.Prefix = pngHead
	// The original resolves; the thumbnail beside it does not, which is what a
	// client that downscaled nothing leaves behind.
	thumbnailKey := objectkey.Thumbnail(eventID, photoID)
	fixture.blobs.StatErrOnCall = func(_ int, key string) error {
		if key == thumbnailKey {
			return interfaces.ErrObjectNotFound
		}
		return nil
	}

	return fixture, eventID, photoID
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

// TestTheConfirmationAndTheReconcilerPublishTheSameJob asserts the agreement
// between the two paths by driving both and comparing what they sent.
//
// Field for field, because that is the whole of the agreement: the peer
// acknowledges a key it has already recorded rather than processing the photo
// again, which is what makes a republish safe, and that only holds while the
// republished message is the one the confirmation sent. A field added to the
// contract, or a change to the key convention, made on one path only is what
// this catches — and the path that is missed is the recovery path, the one that
// exists for photographs nobody is watching.
func TestTheConfirmationAndTheReconcilerPublishTheSameJob(t *testing.T) {
	fixture, eventID, photoID := confirmationFixture()
	// The confirmation's publish is the one that fails, which is the case the
	// reconciler exists for: the row it leaves `uploaded` is what a sweep picks
	// up, and the message it republishes has to be the one that was lost.
	fixture.jobs.ErrOnCall = func(attempt int) error {
		if attempt == 1 {
			return errors.New("the queue is unreachable")
		}
		return nil
	}

	if _, err := fixture.svc.CompleteUpload(context.Background(), eventID, photoID); err != nil {
		t.Fatalf("CompleteUpload: %v — a failed publish is the reconciler's to recover, not the client's to fail", err)
	}

	// The row as the confirmation left it, read rather than assumed: the sweep
	// below is only the recovery this test is about while the row still reads
	// `uploaded`.
	if fixture.photos.Photo.Status != models.PhotoStatusUploaded {
		t.Fatalf("the photo reads %q after the failed publish, want uploaded — that is the state the sweeper looks for",
			fixture.photos.Photo.Status)
	}
	stuck := *fixture.photos.Photo
	// Aged, because the sweep only takes rows older than a normal confirmation
	// takes to publish. The fields the message is built from are the row's.
	stuck.UpdatedAt = time.Now().Add(-time.Hour)
	fixture.photos.Stale = []models.Photo{stuck}

	if _, err := fixture.svc.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	if len(fixture.jobs.Published) != 2 {
		t.Fatalf("published %d jobs, want the confirmation's attempt and the sweep's", len(fixture.jobs.Published))
	}
	confirmed, swept := fixture.jobs.Published[0], fixture.jobs.Published[1]

	// enqueued_at is the one field the two may differ on: it is the clock at
	// publish time rather than part of what the message names. Zeroed on these
	// copies — the fake's slice keeps its own — so the comparison below covers
	// every field that identifies the job, and asserted first so a helper that
	// forgot to stamp it still fails.
	if confirmed.EnqueuedAt == 0 || swept.EnqueuedAt == 0 {
		t.Errorf("a job went out with no enqueued_at: confirmation %+v, sweep %+v", confirmed, swept)
	}
	confirmed.EnqueuedAt, swept.EnqueuedAt = 0, 0
	if confirmed != swept {
		t.Errorf("the two paths published different jobs, so a peer that acknowledged one would refuse the other:\n"+
			"confirmation: %+v\nsweep:        %+v", fixture.jobs.Published[0], fixture.jobs.Published[1])
	}
}

// TestTheConfirmationAndTheReconcilerAnswerAnIllegalMarkDifferently pins the one
// place the two paths deliberately part ways, in both directions.
//
// The job is published before the row records it, so a result can land in
// between and move the photo past `queued`: the mark then has no legal move left
// to make, and failing the request would report an error for a confirmation that
// did its work. The reconciler is not on that ordering and must not borrow the
// answer — a mark it could not write leaves the row out of step with a job that
// is already on the queue, and the count the sweep logs as recovered work is
// exactly what answering it the confirmation's way would inflate.
func TestTheConfirmationAndTheReconcilerAnswerAnIllegalMarkDifferently(t *testing.T) {
	t.Run("the confirmation answers with the row", func(t *testing.T) {
		fixture, eventID, photoID := confirmationFixture()
		fixture.photos.MarkErr = interfaces.ErrIllegalTransition

		photo, err := fixture.svc.CompleteUpload(context.Background(), eventID, photoID)
		if err != nil {
			t.Fatalf("CompleteUpload: %v — a result overtaking the confirmation is not a failed confirmation", err)
		}
		if photo == nil || photo.ID != photoID {
			t.Fatalf("photo = %+v, want the row for %s", photo, photoID)
		}
		// The publish precedes the mark, which is why the mark can lose the race
		// this case is about: without the job there would be nothing for a result
		// to have overtaken.
		if len(fixture.jobs.Published) != 1 || fixture.jobs.Published[0].PhotoID != photoID {
			t.Errorf("published %v, want one job naming %s", fixture.jobs.Published, photoID)
		}
	})

	t.Run("and a mark that failed for any other reason is still an error", func(t *testing.T) {
		fixture, eventID, photoID := confirmationFixture()
		refused := errors.New("connection refused")
		fixture.photos.MarkErr = refused

		if _, err := fixture.svc.CompleteUpload(context.Background(), eventID, photoID); !errors.Is(err, refused) {
			t.Fatalf("CompleteUpload = %v, want %v: the race is the only failure the confirmation answers with the row", err, refused)
		}
	})

	t.Run("the reconciler reports the row it could not move", func(t *testing.T) {
		photo := stuckPhoto()
		fixture := reconcileFixture(photo)
		fixture.photos.MarkErr = interfaces.ErrIllegalTransition

		recovered, err := fixture.svc.ReconcileOnce(context.Background())
		if err != nil {
			t.Fatalf("ReconcileOnce: %v — one photo's failed mark is a log line, not the pass's", err)
		}
		// Not recovered: the row never recorded the job, and this is the number
		// the sweep logs as work it saved. Taking the refusal for success would
		// claim a recovery that did not happen.
		if recovered != 0 {
			t.Errorf("recovered %d photos, want 0: the mark was refused, so the row still reads uploaded", recovered)
		}
		// The job went out before the mark was attempted, so the work is on the
		// queue — which is what makes the next pass's republish safe: the peer
		// ignores a key it has already recorded.
		if len(fixture.jobs.Published) != 1 {
			t.Errorf("published %d jobs, want 1 — the publish precedes the mark", len(fixture.jobs.Published))
		}
	})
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

// abandonedUpload is a pending row whose client last asked for URLs age ago. It
// sits in the table and in the sweep's work queue, and the queue keeps the row as
// it was listed, so a write after the listing reaches only the table.
func abandonedUpload(t *testing.T, age time.Duration) (*dedupFixture, models.Photo) {
	t.Helper()
	return abandonedUploadIn(newDedupFixture(t), age)
}

func abandonedUploadIn(fixture *dedupFixture, age time.Duration) (*dedupFixture, models.Photo) {
	photo := fixture.hold(models.Photo{
		ContentSHA256: hashOf("a"), Status: models.PhotoStatusPending, Bucket: "test-bucket",
		UpdatedAt: time.Now().Add(-age),
	})
	fixture.photos.Stale = []models.Photo{photo}
	return fixture, photo
}

func TestSweepAbandonedUploadsDeletesOriginalAndThumbnail(t *testing.T) {
	fixture, photo := abandonedUpload(t, 25*time.Hour)

	swept, err := fixture.svc.SweepAbandonedUploads(context.Background())
	if err != nil || swept != 1 {
		t.Fatalf("SweepAbandonedUploads = %d, %v, want 1, nil", swept, err)
	}
	got := fixture.photos.Photos[photo.ID]
	if got.Status != models.PhotoStatusFailed || got.FailureCode != service.FailureUploadAbandoned {
		t.Errorf("row = %s/%q, want failed with %q", got.Status, got.FailureCode, service.FailureUploadAbandoned)
	}
	want := []string{photo.ObjectKey, objectkey.Thumbnail(photo.EventID, photo.ID)}
	if !slices.Equal(fixture.blobs.Deleted, want) {
		t.Errorf("deleted %v, want %v", fixture.blobs.Deleted, want)
	}
}

func TestSweepAbandonedUploadsSkipsRecentPending(t *testing.T) {
	fixture, photo := abandonedUpload(t, 23*time.Hour)

	swept, err := fixture.svc.SweepAbandonedUploads(context.Background())
	if err != nil || swept != 0 {
		t.Fatalf("SweepAbandonedUploads = %d, %v, want 0, nil", swept, err)
	}
	if got := fixture.photos.Photos[photo.ID]; got.Status != models.PhotoStatusPending {
		t.Errorf("row = %s, want it left pending", got.Status)
	}
	if len(fixture.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", fixture.blobs.Deleted)
	}
}

// TestSweepLosesToRelink is a client relinking an old pending row after the sweep
// listed it. The listing still names the row; the claim must not.
func TestSweepLosesToRelink(t *testing.T) {
	fixture, photo := abandonedUpload(t, 25*time.Hour)

	if _, err := fixture.request(hashOf("a")); err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}

	swept, err := fixture.svc.SweepAbandonedUploads(context.Background())
	if err != nil || swept != 0 {
		t.Fatalf("SweepAbandonedUploads = %d, %v, want 0, nil", swept, err)
	}
	if got := fixture.photos.Photos[photo.ID]; got.Status != models.PhotoStatusPending {
		t.Errorf("row = %s, want the relinked row left pending", got.Status)
	}
	if len(fixture.blobs.Deleted) != 0 {
		t.Errorf("deleted %v under a client that was just handed URLs for them", fixture.blobs.Deleted)
	}
}

func TestRelinkTouchesPendingRow(t *testing.T) {
	fixture := newDedupFixture(t)
	pending := fixture.hold(models.Photo{
		ContentSHA256: hashOf("a"), Status: models.PhotoStatusPending, Bucket: "test-bucket",
	})
	fixture.hold(models.Photo{
		ContentSHA256: hashOf("b"), Status: models.PhotoStatusUploaded, Bucket: "test-bucket",
	})

	// One relink, one duplicate past pending and one new row: only the relink is
	// touched.
	if _, err := fixture.request(hashOf("a"), hashOf("b"), hashOf("c")); err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}
	if want := []uuid.UUID{pending.ID}; !slices.Equal(fixture.photos.Touched, want) {
		t.Errorf("touched %v, want only the pending row %v", fixture.photos.Touched, want)
	}
}

// TestSweepOutlastsALongUploadURL: a link signed for 48 h must not have its row
// swept out from under it at 24 h.
func TestSweepOutlastsALongUploadURL(t *testing.T) {
	settings := testutil.EventsSettings()
	settings.UploadURLTTL = 48 * time.Hour
	fixture, photo := abandonedUploadIn(newDedupFixtureWith(t, settings), 30*time.Hour)

	swept, err := fixture.svc.SweepAbandonedUploads(context.Background())
	if err != nil || swept != 0 {
		t.Fatalf("SweepAbandonedUploads = %d, %v, want 0, nil", swept, err)
	}
	if got := fixture.photos.Photos[photo.ID]; got.Status != models.PhotoStatusPending {
		t.Errorf("row = %s, want it left pending while its URL can still be used", got.Status)
	}
	if len(fixture.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", fixture.blobs.Deleted)
	}
}

// TestRelinkOfAClaimedRowAnswersConflict is the sweep claiming the row between
// FindByHashes and the touch. Handing out URLs for a failed row would orphan the
// bytes, so the client is told to ask again and then gets a fresh row.
func TestRelinkOfAClaimedRowAnswersConflict(t *testing.T) {
	fixture, _ := abandonedUpload(t, 25*time.Hour)
	fixture.photos.BeforeTouch = func() {
		if swept, err := fixture.svc.SweepAbandonedUploads(context.Background()); err != nil || swept != 1 {
			t.Fatalf("SweepAbandonedUploads = %d, %v, want 1, nil", swept, err)
		}
	}

	batch, err := fixture.request(hashOf("a"))
	if !errors.Is(err, service.ErrUploadConflict) || batch != nil {
		t.Fatalf("RequestUploads = %+v, %v, want nil, ErrUploadConflict", batch, err)
	}
	if len(fixture.blobs.PresignedSizes) != 0 {
		t.Errorf("signed %d uploads for a row the sweep had already failed", len(fixture.blobs.PresignedSizes))
	}
}

// TestSweepDeletesAfterThePassEndsMidClaim: a claim already failed the row, so
// its deletes must not share the pass deadline, or the keys are orphaned for good.
func TestSweepDeletesAfterThePassEndsMidClaim(t *testing.T) {
	fixture, photo := abandonedUpload(t, 25*time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fixture.photos.AfterStaleClaim = cancel

	if _, err := fixture.svc.SweepAbandonedUploads(ctx); err != nil {
		t.Fatalf("SweepAbandonedUploads: %v", err)
	}
	want := []string{photo.ObjectKey, objectkey.Thumbnail(photo.EventID, photo.ID)}
	if !slices.Equal(fixture.blobs.Deleted, want) {
		t.Errorf("deleted %v, want %v despite the pass ending after the claim", fixture.blobs.Deleted, want)
	}
}

// abandonedPair is two pending rows past the cutoff, both in the sweep's queue.
func abandonedPair(t *testing.T) (*dedupFixture, models.Photo, models.Photo) {
	t.Helper()
	fixture := newDedupFixture(t)
	old := time.Now().Add(-25 * time.Hour)
	first := fixture.hold(models.Photo{ContentSHA256: hashOf("a"), Status: models.PhotoStatusPending, Bucket: "test-bucket", UpdatedAt: old})
	second := fixture.hold(models.Photo{ContentSHA256: hashOf("b"), Status: models.PhotoStatusPending, Bucket: "test-bucket", UpdatedAt: old})
	fixture.photos.Stale = []models.Photo{first, second}
	return fixture, first, second
}

// TestSweepLogsAFailedDeleteAndKeepsGoing: the row is already failed when its
// delete fails, so the claim still counts and the next row is still swept.
func TestSweepLogsAFailedDeleteAndKeepsGoing(t *testing.T) {
	fixture, first, second := abandonedPair(t)
	fixture.blobs.DeleteErrOnKey = map[string]error{first.ObjectKey: errors.New("bucket unreachable")}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	swept, err := fixture.svc.SweepAbandonedUploads(context.Background())
	if err != nil || swept != 2 {
		t.Fatalf("SweepAbandonedUploads = %d, %v, want 2, nil", swept, err)
	}
	for _, photo := range []models.Photo{first, second} {
		if got := fixture.photos.Photos[photo.ID]; got.Status != models.PhotoStatusFailed {
			t.Errorf("row %s = %s, want failed", photo.ID, got.Status)
		}
	}
	want := []string{objectkey.Thumbnail(first.EventID, first.ID), second.ObjectKey, objectkey.Thumbnail(second.EventID, second.ID)}
	if !slices.Equal(fixture.blobs.Deleted, want) {
		t.Errorf("deleted %v, want %v", fixture.blobs.Deleted, want)
	}
	if !strings.Contains(logged.String(), first.ObjectKey) || !strings.Contains(logged.String(), "bucket unreachable") {
		t.Errorf("log %q does not name the failed delete", logged.String())
	}
}

// TestSweepLeavesARowWhoseClaimFailed: without a won claim nothing may be
// deleted, since the row may still be a client's live upload.
func TestSweepLeavesARowWhoseClaimFailed(t *testing.T) {
	fixture, first, second := abandonedPair(t)
	fixture.photos.StaleClaimErr = map[uuid.UUID]error{first.ID: errors.New("connection reset")}

	swept, err := fixture.svc.SweepAbandonedUploads(context.Background())
	if err != nil || swept != 1 {
		t.Fatalf("SweepAbandonedUploads = %d, %v, want 1, nil", swept, err)
	}
	if got := fixture.photos.Photos[first.ID]; got.Status != models.PhotoStatusPending {
		t.Errorf("row whose claim failed = %s, want it left pending", got.Status)
	}
	if got := fixture.photos.Photos[second.ID]; got.Status != models.PhotoStatusFailed {
		t.Errorf("next row = %s, want failed", got.Status)
	}
	want := []string{second.ObjectKey, objectkey.Thumbnail(second.EventID, second.ID)}
	if !slices.Equal(fixture.blobs.Deleted, want) {
		t.Errorf("deleted %v, want only the claimed row's %v", fixture.blobs.Deleted, want)
	}
}

func TestStartReconcilerSweepsAbandonedUploads(t *testing.T) {
	settings := testutil.EventsSettings()
	settings.ReconcileInterval = 5 * time.Millisecond
	fixture, photo := abandonedUploadIn(newDedupFixtureWith(t, settings), 25*time.Hour)
	// Signalled from the sweeper's goroutine; the row is read only after the join.
	claimed := make(chan struct{})
	var once sync.Once
	fixture.photos.AfterStaleClaim = func() { once.Do(func() { close(claimed) }) }

	ctx, cancel := context.WithCancel(context.Background())
	join := fixture.svc.StartReconciler(ctx)
	select {
	case <-claimed:
	case <-time.After(2 * time.Second):
		t.Error("the sweeper never failed the abandoned upload")
	}
	cancel()
	join()

	if got := fixture.photos.Photos[photo.ID]; got.Status != models.PhotoStatusFailed || got.FailureCode != service.FailureUploadAbandoned {
		t.Errorf("row = %s/%q, want failed with %q", got.Status, got.FailureCode, service.FailureUploadAbandoned)
	}
}
