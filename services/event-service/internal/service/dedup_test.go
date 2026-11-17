package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// hashOf is the wire form of a digest: standard base64 of the 32 raw bytes.
func hashOf(content string) string {
	digest := sha256.Sum256([]byte(content))
	return base64.StdEncoding.EncodeToString(digest[:])
}

type dedupFixture struct {
	svc     *service.EventService
	photos  *testutil.FakePhotos
	blobs   *testutil.FakeBlobs
	eventID uuid.UUID
}

func newDedupFixture(t *testing.T) *dedupFixture {
	t.Helper()

	eventID := uuid.New()
	photos := &testutil.FakePhotos{}
	blobs := &testutil.FakeBlobs{}
	svc, err := service.NewEventService(
		&testutil.FakeEvents{Event: &models.Event{ID: eventID, Name: "Convocation"}},
		photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, blobs, &testutil.FakeJobs{},
		testutil.EventsSettings(),
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	return &dedupFixture{svc: svc, photos: photos, blobs: blobs, eventID: eventID}
}

func (f *dedupFixture) hold(photo models.Photo) models.Photo {
	photo.ID = uuid.New()
	photo.EventID = f.eventID
	photo.ObjectKey = "events/" + f.eventID.String() + "/" + photo.ID.String() + ".jpg"
	if f.photos.Photos == nil {
		f.photos.Photos = map[uuid.UUID]models.Photo{}
	}
	f.photos.Photos[photo.ID] = photo
	return photo
}

func (f *dedupFixture) request(hashes ...string) (*service.UploadBatch, error) {
	requests := make([]service.UploadRequest, len(hashes))
	for i, hash := range hashes {
		requests[i] = service.UploadRequest{SizeBytes: 1024, SHA256: hash}
	}
	return f.svc.RequestUploads(context.Background(), f.eventID, requests)
}

func TestUploadsRequireAValidHash(t *testing.T) {
	short := base64.StdEncoding.EncodeToString(make([]byte, 16))

	for name, hash := range map[string]string{
		"missing":          "",
		"not base64":       "%%% not base64 %%%",
		"a 16 byte digest": short,
		// Without strict decoding two spellings of one digest would pass as two
		// hashes and slip past the unique index.
		"a non-canonical spelling": hashOf("a")[:42] + "B=",
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newDedupFixture(t)
			// If validation let the hash through, the lookup would answer this
			// instead of ErrInvalidBatch — which also proves an empty hash never
			// reaches the repository, where "" would match every legacy row.
			fixture.photos.HashesErr = errors.New("the repository was reached")

			_, err := fixture.request(hash)
			if !errors.Is(err, service.ErrInvalidBatch) {
				t.Fatalf("err = %v, want ErrInvalidBatch", err)
			}
			if len(fixture.photos.Batches) != 0 {
				t.Errorf("a refused batch created %d rows", len(fixture.photos.Batches))
			}
		})
	}
}

func TestUploadsRefuseTheSameHashTwiceInOneBatch(t *testing.T) {
	fixture := newDedupFixture(t)

	_, err := fixture.request(hashOf("a"), hashOf("a"))
	if !errors.Is(err, service.ErrInvalidBatch) {
		t.Fatalf("err = %v, want ErrInvalidBatch", err)
	}
	if len(fixture.photos.Batches) != 0 {
		t.Errorf("a refused batch created %d rows", len(fixture.photos.Batches))
	}
}

func TestANewHashGetsANewPendingRowWithTheBatchID(t *testing.T) {
	fixture := newDedupFixture(t)

	batch, err := fixture.request(hashOf("a"))
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}

	if len(fixture.photos.Batches) != 1 || len(fixture.photos.Batches[0]) != 1 {
		t.Fatalf("batches = %v, want one batch of one row", fixture.photos.Batches)
	}
	row := fixture.photos.Batches[0][0]
	if row.ContentSHA256 != hashOf("a") {
		t.Errorf("stored hash = %q, want %q", row.ContentSHA256, hashOf("a"))
	}
	if row.BatchID == nil || *row.BatchID != batch.BatchID {
		t.Errorf("stored batch id = %v, want %s", row.BatchID, batch.BatchID)
	}
	if batch.Uploads[0].Upload == nil || batch.Uploads[0].PhotoID != row.ID {
		t.Errorf("target = %+v, want an upload for row %s", batch.Uploads[0], row.ID)
	}
}

func TestAPendingHashIsRelinkedNotRecreated(t *testing.T) {
	fixture := newDedupFixture(t)
	existing := fixture.hold(models.Photo{
		ContentSHA256: hashOf("a"), Status: models.PhotoStatusPending, Bucket: "test-bucket",
	})

	batch, err := fixture.request(hashOf("a"))
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}

	target := batch.Uploads[0]
	if target.PhotoID != existing.ID || target.ObjectKey != existing.ObjectKey {
		t.Errorf("target = %+v, want the existing row %s at %s", target, existing.ID, existing.ObjectKey)
	}
	if target.Upload == nil || target.Duplicate {
		t.Errorf("a pending row must be handed a fresh upload, not reported as a duplicate: %+v", target)
	}
	if len(fixture.photos.Batches) != 0 {
		t.Errorf("a re-link inserted %d batches", len(fixture.photos.Batches))
	}
}

func TestAnUploadedHashIsReportedAsADuplicate(t *testing.T) {
	for _, state := range []models.PhotoStatus{
		models.PhotoStatusUploaded, models.PhotoStatusQueued, models.PhotoStatusCompleted,
	} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newDedupFixture(t)
			existing := fixture.hold(models.Photo{ContentSHA256: hashOf("a"), Status: state})

			batch, err := fixture.request(hashOf("a"))
			if err != nil {
				t.Fatalf("RequestUploads: %v", err)
			}

			target := batch.Uploads[0]
			if !target.Duplicate || target.Status != state || target.PhotoID != existing.ID {
				t.Errorf("target = %+v, want a duplicate of %s in state %s", target, existing.ID, state)
			}
			if target.Upload != nil {
				t.Errorf("a duplicate was handed an upload: %+v", target.Upload)
			}
			if len(fixture.blobs.PresignedSizes) != 0 {
				t.Errorf("a duplicate was presigned: %v", fixture.blobs.PresignedSizes)
			}
			if len(fixture.photos.Batches) != 0 {
				t.Errorf("a duplicate inserted %d batches", len(fixture.photos.Batches))
			}
		})
	}
}

func TestAFailedHashGetsAFreshRow(t *testing.T) {
	fixture := newDedupFixture(t)
	failed := fixture.hold(models.Photo{ContentSHA256: hashOf("a"), Status: models.PhotoStatusFailed})

	batch, err := fixture.request(hashOf("a"))
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}

	target := batch.Uploads[0]
	if target.Duplicate || target.PhotoID == failed.ID || target.Upload == nil {
		t.Errorf("target = %+v, want a fresh row rather than the failed %s", target, failed.ID)
	}
	if len(fixture.photos.Batches) != 1 || fixture.photos.Batches[0][0].ID != target.PhotoID {
		t.Errorf("batches = %v, want the fresh row inserted", fixture.photos.Batches)
	}
}

func TestAnotherEventsHashIsNotADuplicate(t *testing.T) {
	fixture := newDedupFixture(t)
	other := fixture.hold(models.Photo{ContentSHA256: hashOf("a"), Status: models.PhotoStatusCompleted})
	other.EventID = uuid.New()
	fixture.photos.Photos[other.ID] = other

	batch, err := fixture.request(hashOf("a"))
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}
	if batch.Uploads[0].Duplicate || batch.Uploads[0].PhotoID == other.ID {
		t.Errorf("target = %+v, a photo of another event is not a duplicate", batch.Uploads[0])
	}
}

func TestResponseStaysAlignedWithTheRequest(t *testing.T) {
	fixture := newDedupFixture(t)
	existing := fixture.hold(models.Photo{ContentSHA256: hashOf("b"), Status: models.PhotoStatusCompleted})

	batch, err := fixture.request(hashOf("a"), hashOf("b"), hashOf("c"))
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}

	if len(batch.Uploads) != 3 {
		t.Fatalf("uploads = %d, want 3", len(batch.Uploads))
	}
	if !batch.Uploads[1].Duplicate || batch.Uploads[1].PhotoID != existing.ID {
		t.Errorf("uploads[1] = %+v, want the duplicate of %s", batch.Uploads[1], existing.ID)
	}
	rows := fixture.photos.Batches[0]
	if len(rows) != 2 || batch.Uploads[0].PhotoID != rows[0].ID || batch.Uploads[2].PhotoID != rows[1].ID {
		t.Errorf("uploads = %+v, want [0] and [2] to be the new rows %v", batch.Uploads, rows)
	}
	if rows[0].ContentSHA256 != hashOf("a") || rows[1].ContentSHA256 != hashOf("c") {
		t.Errorf("rows carry hashes %q, %q out of request order", rows[0].ContentSHA256, rows[1].ContentSHA256)
	}
}

func TestARacingInsertIsAConflict(t *testing.T) {
	fixture := newDedupFixture(t)
	fixture.photos.BatchErr = gorm.ErrDuplicatedKey

	_, err := fixture.request(hashOf("a"))
	if !errors.Is(err, service.ErrUploadConflict) {
		t.Fatalf("err = %v, want ErrUploadConflict", err)
	}
}
