package service_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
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
	return newDedupFixtureWith(t, testutil.EventsSettings())
}

func newDedupFixtureWith(t *testing.T, settings service.ServiceSettings) *dedupFixture {
	t.Helper()

	eventID := uuid.New()
	photos := &testutil.FakePhotos{}
	blobs := &testutil.FakeBlobs{}
	svc, err := service.NewEventService(
		&testutil.FakeEvents{Event: &models.Event{ID: eventID, Name: "Convocation"}},
		photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, blobs, &testutil.FakeJobs{},
		settings,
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
		// The decoder skips CR and LF, so these decode to 32 bytes but are
		// not the canonical string and would overflow varchar(44).
		"a trailing newline":  hashOf("a") + "\n",
		"an embedded newline": hashOf("a")[:20] + "\r\n" + hashOf("a")[20:],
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

func TestARelinkedPendingPhotoStillGetsItsThumbnailUpload(t *testing.T) {
	fixture := newDedupFixture(t)
	existing := fixture.hold(models.Photo{
		ContentSHA256: hashOf("a"), Status: models.PhotoStatusPending, Bucket: "test-bucket",
	})

	batch, err := fixture.svc.RequestUploads(context.Background(), fixture.eventID,
		[]service.UploadRequest{{SizeBytes: 1024, ThumbnailBytes: 64, SHA256: hashOf("a")}})
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}

	target := batch.Uploads[0]
	if want := objectkey.Thumbnail(fixture.eventID, existing.ID); target.ThumbnailKey != want || target.Thumbnail == nil {
		t.Errorf("thumbnail = %q (%v), want an upload at %q", target.ThumbnailKey, target.Thumbnail, want)
	}
}

func TestAHashLookupFailureIsNotABadBatch(t *testing.T) {
	fixture := newDedupFixture(t)
	lookupErr := errors.New("database is down")
	fixture.photos.HashesErr = lookupErr

	_, err := fixture.request(hashOf("a"))
	// A 422 would blame the client for the server's outage.
	if !errors.Is(err, lookupErr) || errors.Is(err, service.ErrInvalidBatch) {
		t.Fatalf("err = %v, want the lookup failure itself", err)
	}
}

// pendingPhoto holds a pending photo that declares a hash, which is what
// /complete verifies the stored bytes against.
//
// It is the fake's single Photo rather than a row of the table because that is
// the one its status transitions act on.
func (f *dedupFixture) pendingPhoto(declared string) models.Photo {
	photo := models.Photo{
		ID: uuid.New(), EventID: f.eventID, ContentSHA256: declared,
		Status: models.PhotoStatusPending, Bucket: "test-bucket",
	}
	photo.ObjectKey = objectkey.Original(f.eventID, photo.ID, objectkey.DefaultExtension)
	f.photos.Photo = &photo
	return photo
}

func (f *dedupFixture) complete(photo models.Photo) (*models.Photo, error) {
	return f.svc.CompleteUpload(context.Background(), f.eventID, photo.ID)
}

func TestCompleteRejectsBytesThatDoNotMatchTheHash(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	fixture.blobs.Hash = hashOf("something else")

	_, err := fixture.complete(photo)

	rejection, ok := errors.AsType[*service.UploadRejection](err)
	if !errors.Is(err, service.ErrUploadRejected) || !ok || rejection.Reason != "hash_mismatch" {
		t.Fatalf("err = %v, want ErrUploadRejected with reason hash_mismatch", err)
	}
	if got := fixture.photos.Failed[photo.ID]; got != "hash_mismatch" {
		t.Errorf("failure code = %q, want hash_mismatch", got)
	}
	// The thumbnail's key is derived, so only a delete aimed at it removes it.
	for _, key := range []string{photo.ObjectKey, objectkey.Thumbnail(photo.EventID, photo.ID)} {
		if !slices.Contains(fixture.blobs.Deleted, key) {
			t.Errorf("%q was left in the bucket; deleted = %v", key, fixture.blobs.Deleted)
		}
	}
}

func TestCompleteAcceptsMatchingBytes(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	fixture.blobs.Hash = hashOf("declared")

	if _, err := fixture.complete(photo); err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusQueued {
		t.Errorf("status = %s, want queued", got)
	}
	if !fixture.blobs.HashHadDeadline {
		t.Error("the whole-object read ran without a deadline")
	}
}

// The download budget follows the size limit: 25s for the default 20 MiB, scaled
// up in proportion above it, and never below 25s.
func TestTheHashTimeoutScalesWithTheUploadLimit(t *testing.T) {
	const mib = 1 << 20
	tests := map[string]struct {
		maxBytes int64
		want     time.Duration
	}{
		"below the default it keeps the floor": {maxBytes: 1 * mib, want: 25 * time.Second},
		"the default":                          {maxBytes: 20 * mib, want: 25 * time.Second},
		"double the default":                   {maxBytes: 40 * mib, want: 50 * time.Second},
		"a hundred megabytes":                  {maxBytes: 100 * mib, want: 125 * time.Second},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newDedupFixture(t)
			settings := testutil.EventsSettings()
			settings.MaxUploadBytes = tt.maxBytes
			svc, err := service.NewEventService(
				&testutil.FakeEvents{Event: &models.Event{ID: fixture.eventID, Name: "Convocation"}},
				fixture.photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, fixture.blobs, &testutil.FakeJobs{},
				settings,
			)
			if err != nil {
				t.Fatalf("NewEventService: %v", err)
			}
			fixture.svc = svc
			photo := fixture.pendingPhoto(hashOf("declared"))
			fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
			fixture.blobs.Hash = hashOf("declared")

			if _, err := fixture.complete(photo); err != nil {
				t.Fatalf("CompleteUpload: %v", err)
			}
			if got := fixture.blobs.HashTimeLeft; got > tt.want || got < tt.want-5*time.Second {
				t.Errorf("hash budget = %s, want about %s", got, tt.want)
			}
		})
	}
}

func TestCompleteSkipsTheHashForLegacyPhotos(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto("")
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead

	if _, err := fixture.complete(photo); err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	if fixture.blobs.HashCalls != 0 {
		t.Errorf("a photo with no declared hash was hashed %d times", fixture.blobs.HashCalls)
	}
}

func TestCompleteHashesOnlyAfterTheCheapChecks(t *testing.T) {
	tests := map[string]struct {
		size   int64
		prefix []byte
		reason string
	}{
		"too large":          {size: 1<<20 + 1, prefix: pngHead, reason: "too_large"},
		"unsupported format": {size: 1024, prefix: []byte("PK\x03\x04 not an image"), reason: "unsupported_format"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newDedupFixture(t)
			photo := fixture.pendingPhoto(hashOf("declared"))
			fixture.blobs.StatSize, fixture.blobs.Prefix = tt.size, tt.prefix

			_, err := fixture.complete(photo)

			rejection, ok := errors.AsType[*service.UploadRejection](err)
			if !ok || rejection.Reason != tt.reason {
				t.Fatalf("err = %v, want a %s rejection", err, tt.reason)
			}
			if fixture.blobs.HashCalls != 0 {
				t.Errorf("a photo refused as %s was still hashed", tt.reason)
			}
		})
	}
}

func TestCompleteReportsAHashReadFailureAsAServerError(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	fixture.blobs.HashErr = errors.New("the store stalled")

	_, err := fixture.complete(photo)
	if err == nil || errors.Is(err, service.ErrUploadRejected) {
		t.Fatalf("err = %v, want a plain failure: a store outage is not the client's bytes", err)
	}
	// Still pending, so the client can confirm again.
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusPending {
		t.Errorf("status = %s, want pending", got)
	}
}

// The object can vanish between the size lookup and the download. That is the
// same fact the lookup reports, so it gets the same answer: a correctable
// rejection that leaves the photo pending and deletes nothing.
func TestCompleteAnswersNotUploadedWhenTheObjectVanishesBeforeTheHash(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	fixture.blobs.HashErr = fmt.Errorf("sha256 %q: %w", photo.ObjectKey, interfaces.ErrObjectNotFound)

	_, err := fixture.complete(photo)

	rejection, ok := errors.AsType[*service.UploadRejection](err)
	if !ok || rejection.Reason != "not_uploaded" {
		t.Fatalf("err = %v, want a not_uploaded rejection", err)
	}
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusPending {
		t.Errorf("status = %s, want pending so the same link can be retried", got)
	}
	if len(fixture.photos.Failed) != 0 || len(fixture.blobs.Deleted) != 0 {
		t.Errorf("failed = %v, deleted = %v, want nothing touched", fixture.photos.Failed, fixture.blobs.Deleted)
	}
}

func TestARetriedCompleteDoesNotRehashAConfirmedPhoto(t *testing.T) {
	for _, state := range []models.PhotoStatus{models.PhotoStatusUploaded, models.PhotoStatusQueued} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newDedupFixture(t)
			photo := fixture.pendingPhoto(hashOf("declared"))
			fixture.photos.Photo.Status = state
			fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
			// Bytes that changed after the first confirmation, for instance
			// through a presigned PUT used again. Rejecting would delete objects a
			// peer may be reading.
			fixture.blobs.Hash = hashOf("overwritten")

			if _, err := fixture.complete(photo); err != nil {
				t.Fatalf("CompleteUpload retry: %v", err)
			}
			if fixture.blobs.HashCalls != 0 {
				t.Errorf("a %s photo was re-hashed %d times", state, fixture.blobs.HashCalls)
			}
			if len(fixture.blobs.Deleted) != 0 {
				t.Errorf("a retry deleted %v", fixture.blobs.Deleted)
			}
			// An uploaded photo may legitimately go on to queued, as the retry of a
			// confirmation that stopped before its job was published; failed is
			// the one outcome this guards against.
			if got := fixture.photos.Photo.Status; got == models.PhotoStatusFailed {
				t.Errorf("a retry failed a photo that was %s", state)
			}
		})
	}
}

// Every check of the stored object belongs to a pending photo. A retry on one
// that is already confirmed answers the row as it is: an object overwritten
// since, or gone, must not fail or delete what a peer may be reading.
func TestARetriedCompleteReadsNoStorageForAConfirmedPhoto(t *testing.T) {
	objects := map[string]func(*testutil.FakeBlobs){
		"overwritten with a non-image": func(b *testutil.FakeBlobs) { b.StatSize, b.Prefix = 1024, []byte("PK\x03\x04 not an image") },
		"grown past the limit":         func(b *testutil.FakeBlobs) { b.StatSize, b.Prefix = 1<<20+1, pngHead },
		"gone":                         func(b *testutil.FakeBlobs) { b.StatErr = interfaces.ErrObjectNotFound },
		"storage down":                 func(b *testutil.FakeBlobs) { b.StatErr = errors.New("the store stalled") },
	}
	for _, state := range []models.PhotoStatus{models.PhotoStatusUploaded, models.PhotoStatusQueued, models.PhotoStatusCompleted} {
		for name, change := range objects {
			t.Run(string(state)+" "+name, func(t *testing.T) {
				fixture := newDedupFixture(t)
				photo := fixture.pendingPhoto(hashOf("declared"))
				fixture.photos.Photo.Status = state
				change(fixture.blobs)

				got, err := fixture.complete(photo)
				if err != nil {
					t.Fatalf("CompleteUpload retry: %v", err)
				}
				if got.ID != photo.ID {
					t.Errorf("returned photo %s, want %s", got.ID, photo.ID)
				}
				if fixture.blobs.StatCalls+fixture.blobs.PrefixCalls+fixture.blobs.HashCalls != 0 {
					t.Errorf("a %s photo cost %d stats, %d reads, %d hashes", state,
						fixture.blobs.StatCalls, fixture.blobs.PrefixCalls, fixture.blobs.HashCalls)
				}
				if len(fixture.blobs.Deleted) != 0 || len(fixture.photos.Failed) != 0 {
					t.Errorf("a retry deleted %v and failed %v", fixture.blobs.Deleted, fixture.photos.Failed)
				}
			})
		}
	}
}

// An `uploaded` photo is one whose publish failed, so its retry is the one retry
// that still has work to do: it publishes the job, with no storage read.
func TestARetriedCompletePublishesTheJobOfAnUploadedPhoto(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.photos.Photo.Status = models.PhotoStatusUploaded
	jobs := &testutil.FakeJobs{}
	svc, err := service.NewEventService(
		&testutil.FakeEvents{Event: &models.Event{ID: fixture.eventID, Name: "Convocation"}},
		fixture.photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, fixture.blobs, jobs,
		testutil.EventsSettings(),
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	fixture.svc = svc

	got, err := fixture.complete(photo)
	if err != nil {
		t.Fatalf("CompleteUpload retry: %v", err)
	}
	if len(jobs.Published) != 1 || jobs.Published[0].PhotoID != photo.ID {
		t.Errorf("published %v, want one job for photo %s", jobs.Published, photo.ID)
	}
	if got.Status != models.PhotoStatusQueued {
		t.Errorf("status = %s, want queued", got.Status)
	}
	if fixture.blobs.StatCalls != 0 {
		t.Errorf("the retry statted the object %d times", fixture.blobs.StatCalls)
	}
}

// A retry of a queued or completed photo has nothing left to do, so it must not
// publish a second job.
func TestARetriedCompletePublishesNothingForAQueuedOrCompletedPhoto(t *testing.T) {
	for _, state := range []models.PhotoStatus{models.PhotoStatusQueued, models.PhotoStatusCompleted} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newDedupFixture(t)
			photo := fixture.pendingPhoto(hashOf("declared"))
			fixture.photos.Photo.Status = state
			jobs := &testutil.FakeJobs{}
			svc, err := service.NewEventService(
				&testutil.FakeEvents{Event: &models.Event{ID: fixture.eventID, Name: "Convocation"}},
				fixture.photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, fixture.blobs, jobs,
				testutil.EventsSettings(),
			)
			if err != nil {
				t.Fatalf("NewEventService: %v", err)
			}
			fixture.svc = svc

			got, err := fixture.complete(photo)
			if err != nil {
				t.Fatalf("CompleteUpload retry: %v", err)
			}
			if got.Status != state || len(jobs.Published) != 0 {
				t.Errorf("status = %s, published = %v, want the row unchanged and no job", got.Status, jobs.Published)
			}
		})
	}
}

// newThumbnailFixture holds one pending photo whose original and thumbnail are
// both valid images, with the published jobs in reach.
func newThumbnailFixture(t *testing.T) (*dedupFixture, models.Photo, *testutil.FakeJobs) {
	t.Helper()

	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto("")
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	jobs := &testutil.FakeJobs{}
	svc, err := service.NewEventService(
		&testutil.FakeEvents{Event: &models.Event{ID: fixture.eventID, Name: "Convocation"}},
		fixture.photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, fixture.blobs, jobs,
		testutil.EventsSettings(),
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	fixture.svc = svc
	return fixture, photo, jobs
}

// A retry of an `uploaded` photo reads no storage, so a thumbnail not recorded
// before the row left pending would never be recorded at all.
func TestAThumbnailThatFailsToRecordIsRecordedByTheRetry(t *testing.T) {
	fixture, photo, jobs := newThumbnailFixture(t)
	thumbnailKey := objectkey.Thumbnail(photo.EventID, photo.ID)
	fixture.photos.ThumbnailErr = errors.New("connection refused")

	if _, err := fixture.complete(photo); err == nil {
		t.Fatal("CompleteUpload succeeded with the thumbnail unrecorded")
	}
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusPending {
		t.Fatalf("status after the failure = %s, want pending so the retry records the thumbnail", got)
	}
	if len(jobs.Published) != 0 {
		t.Fatalf("published %v before the thumbnail was recorded", jobs.Published)
	}

	fixture.photos.ThumbnailErr = nil
	got, err := fixture.complete(photo)
	if err != nil {
		t.Fatalf("CompleteUpload retry: %v", err)
	}

	if got.ThumbnailKey != thumbnailKey || fixture.photos.Photo.ThumbnailKey != thumbnailKey {
		t.Errorf("thumbnail = %q in the response and %q on the row, want %q",
			got.ThumbnailKey, fixture.photos.Photo.ThumbnailKey, thumbnailKey)
	}
	if len(jobs.Published) != 1 || got.Status != models.PhotoStatusQueued {
		t.Errorf("published %d jobs with status %s, want one job and queued", len(jobs.Published), got.Status)
	}
}

// The thumbnail is written first, so an attempt can record one and then fail at
// MarkUploaded. A retry that finds those bytes bad must not leave the row naming
// the object it just dropped.
func TestARetryClearsARecordedThumbnailThatNoLongerPasses(t *testing.T) {
	fixture, photo, jobs := newThumbnailFixture(t)
	thumbnailKey := objectkey.Thumbnail(photo.EventID, photo.ID)
	fixture.photos.Photo.ThumbnailKey = thumbnailKey
	fixture.blobs.PrefixOnCall = func(_ int, key string) ([]byte, bool) {
		if key == thumbnailKey {
			return []byte("PK\x03\x04 not an image"), true
		}
		return nil, false
	}

	got, err := fixture.complete(photo)
	if err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}

	if got.ThumbnailKey != "" || fixture.photos.Photo.ThumbnailKey != "" {
		t.Errorf("thumbnail = %q in the response and %q on the row, want neither",
			got.ThumbnailKey, fixture.photos.Photo.ThumbnailKey)
	}
	if !slices.Contains(fixture.blobs.Deleted, thumbnailKey) {
		t.Errorf("deleted = %v, want the refused thumbnail removed", fixture.blobs.Deleted)
	}
	if len(jobs.Published) != 1 {
		t.Errorf("published %d jobs, want the photo queued without its thumbnail", len(jobs.Published))
	}
}

// A refused photo stays refused, so nothing is written to its row.
func TestAFailedPhotoRecordsNoThumbnail(t *testing.T) {
	fixture, photo, jobs := newThumbnailFixture(t)
	fixture.photos.Photo.Status = models.PhotoStatusFailed

	if _, err := fixture.complete(photo); !errors.Is(err, interfaces.ErrIllegalTransition) {
		t.Fatalf("err = %v, want the refusal to stand", err)
	}
	if len(fixture.photos.Thumbnails) != 0 || len(jobs.Published) != 0 {
		t.Errorf("recorded %v and published %v for a failed photo", fixture.photos.Thumbnails, jobs.Published)
	}
}

// racingBlobs lets a peer's confirmation land while this one is hashing: the
// row moves to `to` before the mismatching digest comes back, which is the
// window between the read that saw it pending and the rejection.
type racingBlobs struct {
	*testutil.FakeBlobs
	photo *models.Photo
	to    models.PhotoStatus
}

func (b racingBlobs) SHA256(ctx context.Context, bucket, key string) (string, error) {
	b.photo.Status = b.to
	return b.FakeBlobs.SHA256(ctx, bucket, key)
}

func TestARejectionThatLostTheRaceDeletesNothing(t *testing.T) {
	for _, peer := range []models.PhotoStatus{models.PhotoStatusUploaded, models.PhotoStatusFailed} {
		t.Run(string(peer), func(t *testing.T) {
			fixture := newDedupFixture(t)
			photo := fixture.pendingPhoto(hashOf("declared"))
			fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
			fixture.blobs.Hash = hashOf("something else")
			svc, err := service.NewEventService(
				&testutil.FakeEvents{Event: &models.Event{ID: fixture.eventID}},
				fixture.photos, &testutil.FakeFaces{}, &testutil.FakeResults{},
				racingBlobs{FakeBlobs: fixture.blobs, photo: fixture.photos.Photo, to: peer},
				&testutil.FakeJobs{}, testutil.EventsSettings(),
			)
			if err != nil {
				t.Fatalf("NewEventService: %v", err)
			}

			got, err := svc.CompleteUpload(context.Background(), fixture.eventID, photo.ID)

			// The peer's objects are the ones that verified, so they must survive.
			if len(fixture.blobs.Deleted) != 0 {
				t.Errorf("a rejection that lost the race deleted %v", fixture.blobs.Deleted)
			}
			if _, failed := fixture.photos.Failed[photo.ID]; failed {
				t.Errorf("a row that was no longer pending was marked failed")
			}
			if peer == models.PhotoStatusFailed {
				if !errors.Is(err, service.ErrUploadRejected) {
					t.Errorf("err = %v, want ErrUploadRejected", err)
				}
				return
			}
			if err != nil || got.Status != peer {
				t.Errorf("got (%v, %v), want the peer's %s row and no error", got, err, peer)
			}
			if fixture.photos.Photo.Status != peer {
				t.Errorf("status = %s, want it left %s", fixture.photos.Photo.Status, peer)
			}
		})
	}
}
