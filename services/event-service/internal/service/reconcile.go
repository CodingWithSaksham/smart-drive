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
)

// ReconcileSettings are the sweeper's bounds, and exist so a test can describe a
// pass without waiting out a real interval.
type ReconcileSettings struct {
	Interval  time.Duration
	MinAge    time.Duration
	BatchSize int
}

func (s ReconcileSettings) withDefaults() ReconcileSettings {
	if s.Interval <= 0 {
		s.Interval = reconcileInterval
	}
	if s.MinAge <= 0 {
		s.MinAge = reconcileMinAge
	}
	if s.BatchSize <= 0 {
		s.BatchSize = reconcileBatch
	}
	return s
}

// StartReconciler sweeps until ctx is cancelled.
//
// It runs on its own goroutine and never returns an error to a request: a sweep
// that fails is a log line and the next tick, because the alternative — stopping
// the sweeper for the life of the process over one bad pass — is how a temporary
// failure becomes a permanent one.
func (s *EventService) StartReconciler(ctx context.Context, settings ReconcileSettings) {
	settings = settings.withDefaults()

	go func() {
		ticker := time.NewTicker(settings.Interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recovered, err := s.ReconcileOnce(ctx, settings)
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
func (s *EventService) ReconcileOnce(ctx context.Context, settings ReconcileSettings) (int, error) {
	settings = settings.withDefaults()

	stuck, err := s.photos.ListStale(ctx,
		[]models.PhotoStatus{models.PhotoStatusUploaded},
		time.Now().Add(-settings.MinAge),
		settings.BatchSize)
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
	if _, err := s.blobs.Stat(ctx, photo.ObjectKey); err != nil {
		if errors.Is(err, interfaces.ErrObjectNotFound) {
			log.Printf("reconcile: photo %s has no object at %q; marking it failed", photo.ID, photo.ObjectKey)
			if markErr := s.photos.MarkFailed(ctx, photo.ID, reasonObjectMissing); markErr != nil {
				return false, fmt.Errorf("mark photo %s failed: %w", photo.ID, markErr)
			}
			return false, nil
		}
		return false, fmt.Errorf("stat object %q: %w", photo.ObjectKey, err)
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
	if err := s.jobs.PublishJob(ctx, job); err != nil {
		return false, fmt.Errorf("publish job for photo %s: %w", photo.ID, err)
	}

	if err := s.photos.MarkQueued(ctx, photo.ID, job.JobKey); err != nil {
		// The job is on the queue, so the work is not lost; the row is what is
		// out of step, and the next pass sees the photo still `uploaded` and
		// republishes the same key, which the peer ignores.
		return false, fmt.Errorf("mark photo %s queued: %w", photo.ID, err)
	}

	log.Printf("reconcile: republished job %s for photo %s", job.JobKey, photo.ID)
	return true, nil
}
