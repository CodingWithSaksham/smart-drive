package unit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/google/uuid"
)

// TestAServiceWithoutABucketIsRefused covers the one thing no handler test can.
//
// The fixtures construct the service with a bucket of their own, so nothing in
// this suite exercises how `cmd/api` builds it. That gap is not hypothetical: a
// bucket that was never passed left every photo stored against an empty bucket,
// every job refused by the contract for carrying an empty location, and the
// reconciler republishing and failing forever — with the whole suite green,
// because the tests had a bucket the binary did not.
func TestAServiceWithoutABucketIsRefused(t *testing.T) {
	_, err := service.NewEventService(
		&fakeEvents{}, &fakePhotos{}, &fakeFaces{}, &fakeResults{}, &fakeBlobs{}, &fakeJobs{},
		service.ServiceSettings{
			MaxUploadBytes: 1 << 20,
			UploadURLTTL:   time.Minute,
		},
	)
	if err == nil {
		t.Fatal("a service with no bucket was constructed, so every job it publishes would be refused and every photo stored against nothing")
	}
}

// TestAServiceWithoutABatchBoundGetsTheDefault covers the guard that keeps a
// zero setting from being read as "no bound".
func TestAServiceWithoutABatchBoundGetsTheDefault(t *testing.T) {
	// The caller owns the event, and every photo declares a size the gate would
	// accept. Without either, the request is refused before the batch is ever
	// measured — for ownership, or for a size of zero — and the test would pass
	// whatever the bound was, including none at all.
	svc, err := service.NewEventService(
		&fakeEvents{owns: true}, &fakePhotos{}, &fakeFaces{}, &fakeResults{}, &fakeBlobs{}, &fakeJobs{},
		service.ServiceSettings{Bucket: "test-bucket", MaxUploadBytes: 1 << 20, UploadURLTTL: time.Minute},
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}

	uploadable := func(count int) []service.UploadRequest {
		requests := make([]service.UploadRequest, count)
		for i := range requests {
			requests[i] = service.UploadRequest{SizeBytes: 1024}
		}
		return requests
	}

	// One past the default is refused, and refused as a batch: the sentinel is
	// the assertion, because a nil check alone passes on any other refusal —
	// which is exactly how this test used to pass while proving nothing.
	_, err = svc.RequestUploads(context.Background(), uuid.New(), uuid.New(), uploadable(101))
	if !errors.Is(err, service.ErrInvalidBatch) {
		t.Errorf("a batch of 101 was answered with %v, want %v: the default bound is not being applied",
			err, service.ErrInvalidBatch)
	}

	// And the bound is the default rather than something tighter: the batch at
	// the documented maximum is accepted.
	if _, err := svc.RequestUploads(context.Background(), uuid.New(), uuid.New(), uploadable(100)); err != nil {
		t.Errorf("a batch of 100 was refused: %v", err)
	}
}
