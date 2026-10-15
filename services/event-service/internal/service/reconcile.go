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
)

// StartReconciler sweeps until ctx is cancelled.
//
// It runs on its own goroutine and never returns an error to a request: a sweep
// that fails is a log line and the next tick, because the alternative — stopping
// the sweeper for the life of the process over one bad pass — is how a temporary
// failure becomes a permanent one.
func (s *EventService) StartReconciler(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(s.settings.ReconcileInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recovered, err := s.ReconcileOnce(ctx)
				switch {
				case err != nil:
					log.Printf("reconcile: pass failed: %v", err)
				case recovered > 0:
					log.Printf("reconcile: republished %d photos that had been left unqueued", recovered)
				}
			}
		}
	}()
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

	// The same key the confirmation would have used, so a job that did reach the
	// queue is acknowledged by the peer rather than processed twice.
	job := contract.Job{
		SchemaVersion: contract.SchemaVersion,
		JobKey:        contract.JobKey(photo.EventID, photo.ID),
		EventID:       photo.EventID,
		PhotoID:       photo.ID,
		Bucket:        photo.Bucket,
		ObjectKey:     photo.ObjectKey,
		EnqueuedAt:    time.Now().Unix(),
	}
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
