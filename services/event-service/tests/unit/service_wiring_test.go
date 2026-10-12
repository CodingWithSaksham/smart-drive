package unit_test

import (
	"context"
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
	svc, err := service.NewEventService(
		&fakeEvents{}, &fakePhotos{}, &fakeFaces{}, &fakeResults{}, &fakeBlobs{}, &fakeJobs{},
		service.ServiceSettings{Bucket: "test-bucket", MaxUploadBytes: 1 << 20, UploadURLTTL: time.Minute},
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}

	// The default is the bound the batch is held to, so a batch beyond it is
	// refused rather than accepted and then found to exceed something else.
	_, err = svc.RequestUploads(context.Background(), uuid.New(), uuid.New(), make([]service.UploadRequest, 101))
	if err == nil {
		t.Error("a batch of 101 was accepted with no configured bound, so the default is not being applied")
	}
}
