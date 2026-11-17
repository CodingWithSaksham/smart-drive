package service_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

// TestAServiceBuiltFromSettingsItCannotWorkWithIsRefused covers the one thing no
// handler test can.
//
// The fixtures construct the service from testutil.EventsSettings, so nothing in
// this suite exercises how `cmd/api` builds it. That gap is not hypothetical: a
// bucket that was never passed left every photo stored against an empty bucket,
// every job refused by the contract for carrying an empty location, and the
// reconciler republishing and failing forever — with the whole suite green,
// because the tests had a bucket the binary did not.
//
// The other two are the same shape rather than the same accident. Each is a
// limit the service compares against instead of a preference it can fill in for
// itself, so a zero admits nothing: an upload bound of zero fails `size > 0` for
// every request and the presign endpoint answers 400 to each one, telling the
// client its file is too large whatever its size. Neither has a fallback in
// withDefaults, because there is no value that means "no bound".
func TestAServiceBuiltFromSettingsItCannotWorkWithIsRefused(t *testing.T) {
	tests := []struct {
		name     string
		settings service.ServiceSettings
		// consequence is what the unguarded service would do, which is the thing
		// the refusal prevents. Named here so a case cannot be deleted without
		// saying what it was holding.
		consequence string
	}{
		{
			name:        "no bucket",
			settings:    service.ServiceSettings{MaxUploadBytes: 1 << 20, UploadURLTTL: time.Minute},
			consequence: "every job it publishes would be refused and every photo stored against nothing",
		},
		{
			name:        "no upload size limit",
			settings:    service.ServiceSettings{Bucket: "test-bucket", UploadURLTTL: time.Minute},
			consequence: "every upload would be refused as too large, whatever its size",
		},
		{
			name:        "no URL lifetime",
			settings:    service.ServiceSettings{Bucket: "test-bucket", MaxUploadBytes: 1 << 20},
			consequence: "the URLs it hands out would have no lifetime it chose",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			svc, err := service.NewEventService(
				&testutil.FakeEvents{}, &testutil.FakePhotos{}, &testutil.FakeFaces{}, &testutil.FakeResults{}, &testutil.FakeBlobs{}, &testutil.FakeJobs{},
				test.settings,
			)
			if err == nil {
				t.Fatalf("a service was built from %+v, so %s", test.settings, test.consequence)
			}
			// An error alongside a usable service is not a refusal: a caller that
			// logs the error and carries on would be running the service this
			// check exists to prevent.
			if svc != nil {
				t.Error("a refused construction returned a service alongside its error")
			}
		})
	}
}

// TestAServiceWithoutABatchBoundGetsTheDefault covers the guard that keeps a
// zero setting from being read as "no bound".
func TestAServiceWithoutABatchBoundGetsTheDefault(t *testing.T) {
	// The event exists — under the id the requests below name, which is the part
	// that matters — and every photo declares a size the gate would accept. Both
	// matter for the same reason: the request is refused before the batch is ever
	// measured — for a missing event, or for a size of zero — and the test would
	// then pass whatever the bound was, including none at all.
	eventID := uuid.New()
	svc, err := service.NewEventService(
		&testutil.FakeEvents{Event: &models.Event{ID: eventID}}, &testutil.FakePhotos{}, &testutil.FakeFaces{}, &testutil.FakeResults{}, &testutil.FakeBlobs{}, &testutil.FakeJobs{},
		service.ServiceSettings{Bucket: "test-bucket", MaxUploadBytes: 1 << 20, UploadURLTTL: time.Minute},
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}

	uploadable := func(count int) []service.UploadRequest {
		requests := make([]service.UploadRequest, count)
		for i := range requests {
			requests[i] = service.UploadRequest{SizeBytes: 1024, SHA256: hashOf(fmt.Sprint(i))}
		}
		return requests
	}

	// One past the default is refused, and refused as a batch: the sentinel is
	// the assertion, because a nil check alone passes on any other refusal —
	// which is exactly how this test used to pass while proving nothing.
	_, err = svc.RequestUploads(context.Background(), eventID, uploadable(101))
	if !errors.Is(err, service.ErrInvalidBatch) {
		t.Errorf("a batch of 101 was answered with %v, want %v: the default bound is not being applied",
			err, service.ErrInvalidBatch)
	}

	// And the bound is the default rather than something tighter: the batch at
	// the documented maximum is accepted.
	if _, err := svc.RequestUploads(context.Background(), eventID, uploadable(100)); err != nil {
		t.Errorf("a batch of 100 was refused: %v", err)
	}
}
