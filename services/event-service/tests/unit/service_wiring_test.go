package unit_test

import (
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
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
