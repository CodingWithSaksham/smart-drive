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
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"
)

// The reconciler's bounds. They are constants rather than configuration because
// nothing has needed to tune them yet; a deployment that does can have them
// promoted, and the sweeper's own tests describe the behaviour either way.
const (
	// reconcileInterval is how often the sweeper looks.
	reconcileInterval = 5 * time.Minute
	// reconcileMinAge is how long a photo has to have been sitting in `uploaded`
	// before it is swept. It has to comfortably exceed the time a normal
	// confirmation takes to publish, or the sweeper would race the request that
	// is about to do the work itself.
	reconcileMinAge = 10 * time.Minute
	// reconcileBatch bounds one pass, so a backlog is worked down over several
	// rather than in one unbounded query.
	reconcileBatch = 100

	// reconcilePassTimeout bounds one pass.
	//
	// The row writes inside a pass run on the process context, which has no
	// deadline: one query that stops making progress would end the sweeper for
	// the life of the process rather than for one tick. Generous next to the
	// work — a full batch against a healthy database — because it is a backstop
	// against a hang, not a budget for the pass.
	reconcilePassTimeout = 2 * time.Minute

	// coverSweepRetryDelay is how long a cover object whose delete failed waits
	// before the sweep tries it again.
	coverSweepRetryDelay = 30 * time.Minute
	// coverDeferTimeout bounds recording that delay. It has its own budget because
	// the delete that failed may have used up what was left of the pass.
	coverDeferTimeout = 5 * time.Second

	// pendingAbandonAfter is how long a pending photo can go without a request or
	// a relink before the sweep fails it and deletes whatever bytes it has. The
	// sweep waits for UPLOAD_URL_TTL plus an hour instead when that is longer
	// (the TTL may be up to 7 days): a PUT through a link still valid after the
	// sweep would land bytes on a failed row that nothing deletes.
	pendingAbandonAfter = 24 * time.Hour
	// abandonedDeleteTimeout bounds deleting a claimed upload's two objects. It has
	// its own budget because the claim already failed the row: deletes cut off by
	// the pass deadline would orphan the keys, and no later pass would find them.
	abandonedDeleteTimeout = 2 * storageTimeout
)

// StartReconciler sweeps until ctx is cancelled, and returns a join handle: a
// function that returns once the sweeper has stopped.
//
// It runs on its own goroutine and never returns an error to a request: a sweep
// that fails is a log line and the next tick, because the alternative — stopping
// the sweeper for the life of the process over one bad pass — is how a temporary
// failure becomes a permanent one.
//
// The handle is what lets the process that starts this loop close the database
// pool underneath it safely. A sweep reads the photos table and writes to it,
// and a pass that is still running when the pool is closed fails its queries
// against a database that no longer exists — in the one place whose whole job is
// to recover work that would otherwise be lost. It waits for the loop to have
// *returned*, so it must be called after ctx is cancelled: waiting on a sweeper
// whose context is still alive is waiting for a loop that has no reason to stop.
// A cancelled context also stops the loop from starting anything new — a tick
// that was already buffered when the cancellation arrived is discarded rather
// than swept — so the wait is for the pass that was already running and nothing
// else. A pass is bounded (reconcilePassTimeout, and the per-call storage
// timeouts inside it), so the wait is finite.
func (s *EventService) StartReconciler(ctx context.Context) func() {
	stopped := make(chan struct{})
	go func() {
		// Closed by a defer rather than before the return below, so that the one
		// path out of this goroutine is the only place the handle has to be
		// closed: a handle left unclosed is a caller waiting on a loop that has
		// already ended.
		defer close(stopped)

		ticker := time.NewTicker(s.settings.ReconcileInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A tick that was already buffered when the context was cancelled
				// must not start a pass. A select with both arms ready picks between
				// them at random, so the `ctx.Done` arm above does not win by being
				// written first, and this is the only path into a pass: the check
				// belongs here rather than before the select, where a cancellation
				// landing between the check and the select would leave the same hole.
				//
				// The pass a tick starts after the cancellation is not harmlessly
				// empty: the per-photo check inside ReconcileOnce stops it before it
				// queues anything, but only *after* it has queried the photos table —
				// against a pool the caller is entitled to close the moment this
				// loop's handle returns. What it costs an uncancelled sweeper is one
				// query; what it costs a shutting-down one is a query against a
				// database that no longer exists.
				//
				// Only the start of a pass is at stake here. Cancellation arriving
				// mid-pass is already covered: the per-photo check stops the pass
				// before its next photo, and every call it is inside carries its own
				// deadline, so it spends one call's worth of work rather than a whole
				// batch's.
				if ctx.Err() != nil {
					return
				}

				// Guarded per pass: this goroutine parses what is in the photos
				// table, and a panic in one sweep would otherwise end the sweeper
				// for the life of the process — silently, since nothing else
				// notices a sweeper that has stopped sweeping. recovered keeps its
				// zero value if the pass panics partway, which reads correctly as
				// "this pass recovered nothing".
				var recovered int
				err := utils.Guard("reconcile: a sweep", func() error {
					var passErr error
					recovered, passErr = s.ReconcileOnce(ctx)
					return passErr
				})
				switch {
				case err != nil:
					log.Printf("reconcile: pass failed: %v", err)
				case recovered > 0:
					log.Printf("reconcile: republished %d photos that had been left unqueued", recovered)
				}

				// Guarded on its own, so a failed photo pass still sweeps the covers.
				if ctx.Err() != nil {
					return
				}
				var swept int
				err = utils.Guard("reconcile: a cover sweep", func() error {
					var passErr error
					swept, passErr = s.SweepCoverObjects(ctx)
					return passErr
				})
				switch {
				case err != nil:
					log.Printf("reconcile: cover sweep failed: %v", err)
				case swept > 0:
					log.Printf("reconcile: removed %d cover objects", swept)
				}

				if ctx.Err() != nil {
					return
				}
				var abandoned int
				err = utils.Guard("reconcile: an abandoned-upload sweep", func() error {
					var passErr error
					abandoned, passErr = s.SweepAbandonedUploads(ctx)
					return passErr
				})
				switch {
				case err != nil:
					log.Printf("reconcile: abandoned-upload sweep failed: %v", err)
				case abandoned > 0:
					log.Printf("reconcile: failed %d abandoned uploads", abandoned)
				}
			}
		}
	}()

	return func() { <-stopped }
}

// ReconcileOnce republishes the jobs of photos that were never queued, and
// reports how many it recovered.
//
// It exists because the confirmation path can lose a publish without losing the
// photo: publishing happens after the object and the row are durable precisely
// so that a failure there is recoverable, and this is what recovers it. The photo
// is left `uploaded` by a failed publish, which is the state this looks for.
//
// It deliberately does **not** sweep photos in `queued`. A queued photo whose
// result was lost cannot be recovered by republishing: the peer acknowledges a
// job key it has already recorded, so a second copy of the same job produces no
// second result. That is a property of the contract rather than an omission
// here, and pretending otherwise would spend requests to no effect.
func (s *EventService) ReconcileOnce(ctx context.Context) (int, error) {
	// The pass is bounded here rather than by whoever started it: the queries
	// below run on the sweeper's context, which is the process's and carries no
	// deadline, so one that stops making progress would end the sweeper for the
	// life of the process rather than for one tick.
	ctx, cancelPass := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancelPass()

	stuck, err := s.photos.ListStale(ctx,
		[]models.PhotoStatus{models.PhotoStatusUploaded},
		time.Now().Add(-reconcileMinAge),
		reconcileBatch)
	if err != nil {
		return 0, fmt.Errorf("list photos awaiting a job: %w", err)
	}

	recovered := 0
	for _, photo := range stuck {
		if err := ctx.Err(); err != nil {
			return recovered, err
		}

		republished, err := s.requeue(ctx, photo)
		switch {
		case err != nil:
			// One photo's failure is not the pass's: the rest are still worth
			// recovering, and the next tick will come back to this one.
			log.Printf("reconcile: photo %s could not be requeued: %v", photo.ID, err)
		case republished:
			recovered++
		}
	}

	return recovered, nil
}

// SweepCoverObjects removes one bounded batch of cover objects that are due, and
// reports how many it removed. One object's failure holds its row back for a while
// and does not stop the rest. Keys are never reused, so two instances sweeping the
// same row delete the same dead object twice, which is harmless.
func (s *EventService) SweepCoverObjects(ctx context.Context) (int, error) {
	ctx, cancelPass := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancelPass()

	due, err := s.events.ListDueCoverObjects(ctx, reconcileBatch)
	if err != nil {
		return 0, fmt.Errorf("list due cover objects: %w", err)
	}

	swept := 0
	for _, row := range due {
		if err := ctx.Err(); err != nil {
			return swept, err
		}

		removed, err := s.sweepCoverObject(ctx, row)
		switch {
		case err != nil:
			log.Printf("reconcile: cover object %s could not be removed: %v", row.ID, err)
		case removed:
			swept++
		}
	}
	return swept, nil
}

// SweepAbandonedUploads fails one bounded batch of photos left pending for
// pendingAbandonAfter and deletes their objects, and reports how many it failed.
//
// Each row is claimed against the same cutoff it was listed with, and only a won
// claim deletes: a relink between the listing and the claim moves updated_at, so
// the claim loses and the client keeps the row it was just handed URLs for.
func (s *EventService) SweepAbandonedUploads(ctx context.Context) (int, error) {
	ctx, cancelPass := context.WithTimeout(ctx, reconcilePassTimeout)
	defer cancelPass()

	cutoff := time.Now().Add(-max(pendingAbandonAfter, s.settings.UploadURLTTL+time.Hour))
	abandoned, err := s.photos.ListStale(ctx,
		[]models.PhotoStatus{models.PhotoStatusPending}, cutoff, reconcileBatch)
	if err != nil {
		return 0, fmt.Errorf("list abandoned uploads: %w", err)
	}

	swept := 0
	for _, photo := range abandoned {
		if err := ctx.Err(); err != nil {
			return swept, err
		}

		claimed, err := s.photos.FailStalePending(ctx, photo.ID, cutoff, FailureUploadAbandoned)
		switch {
		case err != nil:
			log.Printf("reconcile: abandoned upload %s could not be failed: %v", photo.ID, err)
		case claimed:
			deleteCtx, cancelDelete := context.WithTimeout(context.WithoutCancel(ctx), abandonedDeleteTimeout)
			s.deleteUploadObjects(deleteCtx, &photo, "reconcile: delete abandoned object")
			cancelDelete()
			swept++
		}
	}
	return swept, nil
}

// sweepCoverObject removes one object and then its row, so a failed delete leaves
// the row to try again once its delay has passed.
func (s *EventService) sweepCoverObject(ctx context.Context, row models.CoverObject) (bool, error) {
	due, live, err := s.events.CheckDueCoverObject(ctx, row.ID)
	if err != nil || !due {
		return false, err
	}
	if live {
		// The event owns this object now, and replacing the cover or deleting the
		// event removes it. Only the stale row goes.
		log.Printf("reconcile: cover object %s names a live cover; keeping the object", row.ID)
		return false, s.events.DeleteCoverObject(ctx, row.ID)
	}

	deleteCtx, cancelDelete := storageCtx(ctx)
	err = s.blobs.Delete(deleteCtx, row.Bucket, row.ObjectKey)
	cancelDelete()
	if err != nil && !errors.Is(err, interfaces.ErrObjectNotFound) {
		deferCtx, cancelDefer := context.WithTimeout(context.WithoutCancel(ctx), coverDeferTimeout)
		defer cancelDefer()
		if deferErr := s.events.DeferCoverObject(deferCtx, row.ID, coverSweepRetryDelay); deferErr != nil {
			log.Printf("reconcile: cover object %s could not be held back: %v", row.ID, deferErr)
		}
		return false, fmt.Errorf("delete object %q: %w", row.ObjectKey, err)
	}

	if err := s.events.DeleteCoverObject(ctx, row.ID); err != nil {
		return false, err
	}
	return true, nil
}

// requeue republishes one photo's job, or reports that it should be left alone.
func (s *EventService) requeue(ctx context.Context, photo models.Photo) (bool, error) {
	// The object is checked before the job is sent. A row whose object is gone
	// is not recoverable by queueing work that cannot fetch it — the peer would
	// fetch, fail, and publish a terminal failure — so the photo is marked
	// failed here, where the reason is known, instead of one round trip later.
	// Bounded like a request's: the reconciler runs on the process context, which
	// has no deadline, so a bucket that accepts a connection and then stalls
	// would block this goroutine for good and no later tick would ever run.
	statCtx, cancelStat := storageCtx(ctx)
	_, statErr := s.blobs.Stat(statCtx, photo.Bucket, photo.ObjectKey)
	cancelStat()

	if statErr != nil {
		if errors.Is(statErr, interfaces.ErrObjectNotFound) {
			log.Printf("reconcile: photo %s has no object at %q; marking it failed", photo.ID, photo.ObjectKey)
			if markErr := s.photos.MarkFailed(ctx, photo.ID, reasonObjectMissing); markErr != nil {
				return false, fmt.Errorf("mark photo %s failed: %w", photo.ID, markErr)
			}
			return false, nil
		}
		return false, fmt.Errorf("stat object %q: %w", photo.ObjectKey, statErr)
	}

	// The same job the confirmation builds, from the one place a job is built: a
	// job that did reach the queue is then acknowledged by the peer rather than
	// processed twice, and that has to hold for every field the peer reads.
	job := jobFor(photo)
	publishCtx, cancelPublish := storageCtx(ctx)
	err := s.jobs.PublishJob(publishCtx, job)
	cancelPublish()
	if err != nil {
		return false, fmt.Errorf("publish job for photo %s: %w", photo.ID, err)
	}

	if err := s.photos.MarkQueued(ctx, photo.ID); err != nil {
		// The job is on the queue, so the work is not lost; the row is what is
		// out of step, and the next pass sees the photo still `uploaded` and
		// republishes the same key, which the peer ignores.
		return false, fmt.Errorf("mark photo %s queued: %w", photo.ID, err)
	}

	log.Printf("reconcile: republished job %s for photo %s", job.JobKey, photo.ID)
	return true, nil
}

// jobFor is the one place a job message is assembled, so the confirmation and
// the reconciler cannot disagree about what the peer is sent.
//
// The two send the same message on purpose: a key the peer has already recorded
// is acknowledged without being processed again, which is what makes a second
// copy safe and the recovery above worth attempting at all. Two copies of the
// literal make that agreement something every change has to remember — and the
// copy that is missed publishes a message the peer refuses, from the path whose
// whole job is photographs nobody is watching.
func jobFor(photo models.Photo) contract.Job {
	return contract.Job{
		MessageType:   contract.MessageTypeJob,
		SchemaVersion: contract.SchemaVersion,
		JobKey:        contract.JobKey(photo.EventID, photo.ID),
		EventID:       photo.EventID,
		PhotoID:       photo.ID,
		Bucket:        photo.Bucket,
		ObjectKey:     photo.ObjectKey,
		EnqueuedAt:    time.Now().Unix(),
	}
}
