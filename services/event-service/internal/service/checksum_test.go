package service_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"
)

// newSigningFixture is the dedup fixture with UPLOAD_CHECKSUM_SIGNING set as asked.
func newSigningFixture(t *testing.T, signing bool) *dedupFixture {
	t.Helper()

	fixture := newDedupFixture(t)
	settings := testutil.EventsSettings()
	settings.UploadChecksumSigning = signing

	svc, err := service.NewEventService(
		&testutil.FakeEvents{Event: &models.Event{ID: fixture.eventID, Name: "Convocation"}},
		fixture.photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, fixture.blobs, &testutil.FakeJobs{},
		settings,
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	fixture.svc = svc
	return fixture
}

// requestWithThumbnail asks for one photo and its thumbnail, so the fake records
// the original's checksum first and the thumbnail's second.
func (f *dedupFixture) requestWithThumbnail(t *testing.T, hash string) {
	t.Helper()

	_, err := f.svc.RequestUploads(context.Background(), f.eventID,
		[]service.UploadRequest{{SizeBytes: 1024, ThumbnailBytes: 64, SHA256: hash}})
	if err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}
}

func TestANewRowIsSignedOnlyWhenTheSettingIsOn(t *testing.T) {
	hash := hashOf("a")

	for name, tt := range map[string]struct {
		signing   bool
		checksums []string
	}{
		"on":  {signing: true, checksums: []string{hash, ""}},
		"off": {signing: false, checksums: []string{"", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSigningFixture(t, tt.signing)

			fixture.requestWithThumbnail(t, hash)

			if !slices.Equal(fixture.blobs.PresignedChecksums, tt.checksums) {
				t.Errorf("checksums signed = %q, want %q", fixture.blobs.PresignedChecksums, tt.checksums)
			}
			if len(fixture.photos.Batches) != 1 || len(fixture.photos.Batches[0]) != 1 {
				t.Fatalf("batches = %v, want one batch of one row", fixture.photos.Batches)
			}
			if got := fixture.photos.Batches[0][0].ChecksumSigned; got != tt.signing {
				t.Errorf("ChecksumSigned = %v, want %v", got, tt.signing)
			}
		})
	}
}

// A relink follows the row, never the setting. If the setting decided, turning it
// off would issue an unsigned link for a row /complete no longer re-hashes, and
// turning it on would sign a row an older unsigned link can still write to.
func TestARelinkFollowsTheRowsFlagWhateverTheSetting(t *testing.T) {
	hash := hashOf("a")

	for name, tt := range map[string]struct {
		signing, flagged bool
		checksums        []string
	}{
		"flag true, setting off":  {signing: false, flagged: true, checksums: []string{hash, ""}},
		"flag true, setting on":   {signing: true, flagged: true, checksums: []string{hash, ""}},
		"flag false, setting on":  {signing: true, flagged: false, checksums: []string{"", ""}},
		"flag false, setting off": {signing: false, flagged: false, checksums: []string{"", ""}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newSigningFixture(t, tt.signing)
			existing := fixture.hold(models.Photo{
				ContentSHA256: hash, Status: models.PhotoStatusPending, Bucket: "test-bucket",
				ChecksumSigned: tt.flagged,
			})

			fixture.requestWithThumbnail(t, hash)

			if !slices.Equal(fixture.blobs.PresignedChecksums, tt.checksums) {
				t.Errorf("checksums signed = %q, want %q", fixture.blobs.PresignedChecksums, tt.checksums)
			}
			if len(fixture.photos.Batches) != 0 {
				t.Errorf("a relink inserted %d batches", len(fixture.photos.Batches))
			}
			if got := fixture.photos.Photos[existing.ID].ChecksumSigned; got != tt.flagged {
				t.Errorf("ChecksumSigned = %v after a relink, want it left %v", got, tt.flagged)
			}
		})
	}
}

func TestCompleteReadsNoBodyForASignedRow(t *testing.T) {
	fixture := newDedupFixture(t)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.photos.Photo.ChecksumSigned = true
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	// A digest that would fail the photo, had anything read it.
	fixture.blobs.Hash = hashOf("never read")

	if _, err := fixture.complete(photo); err != nil {
		t.Fatalf("CompleteUpload: %v", err)
	}
	if fixture.blobs.HashCalls != 0 {
		t.Errorf("a signed row was downloaded %d times, want 0", fixture.blobs.HashCalls)
	}
	if got := fixture.photos.Photo.Status; got != models.PhotoStatusQueued {
		t.Errorf("status = %s, want queued", got)
	}
}

func TestCompleteStillRunsTheCheapChecksForASignedRow(t *testing.T) {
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
			fixture.photos.Photo.ChecksumSigned = true
			fixture.blobs.StatSize, fixture.blobs.Prefix = tt.size, tt.prefix

			_, err := fixture.complete(photo)

			rejection, ok := errors.AsType[*service.UploadRejection](err)
			if !ok || rejection.Reason != tt.reason {
				t.Fatalf("err = %v, want a %s rejection", err, tt.reason)
			}
		})
	}
}

// The setting does not reach /complete: an unflagged row is re-hashed even with it
// on, because its link may have been signed without the checksum.
func TestCompleteStillRehashesAnUnflaggedRowWithTheSettingOn(t *testing.T) {
	fixture := newSigningFixture(t, true)
	photo := fixture.pendingPhoto(hashOf("declared"))
	fixture.blobs.StatSize, fixture.blobs.Prefix = 1024, pngHead
	fixture.blobs.Hash = hashOf("something else")

	_, err := fixture.complete(photo)

	rejection, ok := errors.AsType[*service.UploadRejection](err)
	if !ok || rejection.Reason != "hash_mismatch" {
		t.Fatalf("err = %v, want a hash_mismatch rejection", err)
	}
	if fixture.blobs.HashCalls != 1 {
		t.Errorf("hash calls = %d, want 1", fixture.blobs.HashCalls)
	}
}

// A cover has no re-hash at /complete, so the signature is what binds a link to the
// bytes that were declared, whatever the rollout setting says.
func TestACoverIsAlwaysSignedWithItsChecksum(t *testing.T) {
	hash := hashOf("cover")

	for name, signing := range map[string]bool{"setting on": true, "setting off": false} {
		t.Run(name, func(t *testing.T) {
			fixture := newSigningFixture(t, signing)

			if _, err := fixture.svc.RequestCover(context.Background(), fixture.eventID, 1024, hash); err != nil {
				t.Fatalf("RequestCover: %v", err)
			}
			if !slices.Equal(fixture.blobs.PresignedChecksums, []string{hash}) {
				t.Errorf("checksums signed = %q, want [%q]", fixture.blobs.PresignedChecksums, hash)
			}
		})
	}
}
