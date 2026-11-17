package handlers_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// A thumbnail is the single largest browser-egress lever the service has — a grid
// of full-size photos is roughly sixty times the bytes of the same grid at
// thumbnail size — so the route has to hand out somewhere to put one. What it
// must not do is let the client choose where, which is why the key is derived
// from the photo's ids exactly as the original's is.

func TestUploadBatchOffersAThumbnailWhenAsked(t *testing.T) {
	eventID := uuid.New()

	tests := []struct {
		name          string
		body          string
		wantThumbnail bool
	}{
		{
			name:          "a declared thumbnail size gets a second upload",
			body:          `{"photos":[{"size_bytes":524288,"sha256":"ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs=","thumbnail_size_bytes":81920}]}`,
			wantThumbnail: true,
		},
		{
			// Optional rather than required: a client that has not downscaled
			// anything still gets its original through.
			name:          "no thumbnail size gets only the original",
			body:          `{"photos":[{"size_bytes":524288,"sha256":"ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs="}]}`,
			wantThumbnail: false,
		},
		{
			name:          "an explicit zero is the same as omitting it",
			body:          `{"photos":[{"size_bytes":524288,"sha256":"ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs=","thumbnail_size_bytes":0}]}`,
			wantThumbnail: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, callerID.String())
			// The event has to exist: the batch is inserted against its id, so
			// the service reads it first and a fake holding none answers 404
			// before this test's subject — the thumbnail each upload carries — is
			// ever reached.
			fixture.events.Event = &models.Event{ID: eventID, OwnerID: callerID, Name: "Convocation"}

			response := send(t, fixture.app, http.MethodPost,
				"/events/"+eventID.String()+"/uploads", test.body)

			if response.StatusCode != fiber.StatusCreated {
				t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusCreated)
			}

			var batch service.UploadBatch
			decodeResponse(t, response, &batch)
			if len(batch.Uploads) != 1 {
				t.Fatalf("uploads = %d, want 1", len(batch.Uploads))
			}
			target := batch.Uploads[0]

			if !test.wantThumbnail {
				if target.ThumbnailKey != "" || target.Thumbnail != nil {
					t.Fatalf("a thumbnail was offered for a photo that declared none: %+v", target)
				}
				return
			}

			if target.Thumbnail == nil || target.Thumbnail.URL == "" {
				t.Fatal("a declared thumbnail size got no upload URL")
			}
			if target.ThumbnailKey == "" {
				t.Fatal("a thumbnail upload came with no key")
			}

			// Derived, not supplied: the client never chooses a key, so one
			// upload cannot be aimed at another photo's object or outside the
			// event's prefix.
			photoID := target.PhotoID
			if !strings.HasPrefix(target.ThumbnailKey, fmt.Sprintf("events/%s/thumbnails/%s", eventID, photoID)) {
				t.Errorf("thumbnail key = %q, want it derived from the event and photo ids", target.ThumbnailKey)
			}
			if target.ThumbnailKey == target.ObjectKey {
				t.Error("the thumbnail key is the original's, so one would overwrite the other")
			}
		})
	}
}

func TestCompleteUploadRecordsAThumbnailThatLanded(t *testing.T) {
	eventID := uuid.New()
	photoID := uuid.New()
	objectKey := fmt.Sprintf("events/%s/%s.jpg", eventID, photoID)
	thumbnailKey := fmt.Sprintf("events/%s/thumbnails/%s.jpg", eventID, photoID)

	fixture := newEventsFixture(t, callerID.String())
	// Pending, which is where a client that has just been handed its upload URLs
	// leaves the row. The status is named rather than left off because the
	// confirmation's first write is guarded on it: a row with no status is one
	// Postgres cannot hold, and the move it would be asked for is refused —
	// which quietly sends this down the retry path instead of the ordinary one
	// this test is about.
	fixture.photos.Photo = &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending}
	fixture.blobs.StatSize = 1024
	fixture.blobs.Prefix = pngSignature

	response := send(t, fixture.app, http.MethodPost,
		fmt.Sprintf("/events/%s/photos/%s/complete", eventID, photoID), "")

	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
	}

	if got := fixture.photos.Thumbnails[photoID]; got != thumbnailKey {
		t.Errorf("recorded thumbnail key = %q, want %q", got, thumbnailKey)
	}
}

func TestCompleteUploadSucceedsWithoutAThumbnail(t *testing.T) {
	// The ordinary case for a client that has not downscaled anything: the photo
	// is complete, the listing falls back to the original, and nothing treats the
	// absence as a failure.
	eventID := uuid.New()
	photoID := uuid.New()

	fixture := newEventsFixture(t, callerID.String())
	fixture.photos.Photo = &models.Photo{
		ID: photoID, EventID: eventID, Bucket: "test-bucket",
		ObjectKey: fmt.Sprintf("events/%s/%s.jpg", eventID, photoID),
		// Named, not defaulted: the confirmation's first write is guarded on the
		// state it finds, and a row without one is a row Postgres cannot hold.
		Status: models.PhotoStatusPending,
	}
	fixture.blobs.StatSize = 1024
	fixture.blobs.Prefix = pngSignature
	// The original resolves; the thumbnail beside it does not, which is what a
	// lookup for something never uploaded finds.
	fixture.blobs.StatErrOnCall = func(call int, _ string) error {
		if call == 1 {
			return nil
		}
		return interfaces.ErrObjectNotFound
	}

	response := send(t, fixture.app, http.MethodPost,
		fmt.Sprintf("/events/%s/photos/%s/complete", eventID, photoID), "")

	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want %d — a missing thumbnail is not a failure", response.StatusCode, fiber.StatusOK)
	}
	if _, recorded := fixture.photos.Thumbnails[photoID]; recorded {
		t.Error("a thumbnail key was recorded for a photo whose thumbnail never arrived")
	}
}
