package service_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

var zipHead = []byte{'P', 'K', 0x03, 0x04, 0x14, 0, 0, 0, 0x08, 0, 0, 0}

// coverHash is a well-formed declared hash: the canonical base64 of 32 bytes.
var coverHash = hashOf("cover")

type coverFixture struct {
	svc      *service.EventService
	events   *testutil.FakeEvents
	blobs    *testutil.FakeBlobs
	eventID  uuid.UUID
	liveKey  string
	settings service.ServiceSettings
}

// newCoverFixture holds one event, with storage answering a valid PNG for any key.
func newCoverFixture(t *testing.T) *coverFixture {
	t.Helper()

	eventID := uuid.New()
	events := &testutil.FakeEvents{Event: &models.Event{ID: eventID, Name: "Convocation"}}
	blobs := &testutil.FakeBlobs{StatSize: 1024, Prefix: pngHead}
	settings := testutil.EventsSettings()
	svc, err := service.NewEventService(
		events, &testutil.FakePhotos{}, &testutil.FakeFaces{}, &testutil.FakeResults{}, blobs, &testutil.FakeJobs{},
		settings,
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	return &coverFixture{
		svc: svc, events: events, blobs: blobs, eventID: eventID,
		liveKey: objectkey.Cover(eventID, uuid.New()), settings: settings,
	}
}

// withCover gives the event a confirmed cover from an earlier upload.
func (f *coverFixture) withCover() *coverFixture {
	f.events.Event.CoverBucket = "older-bucket"
	f.events.Event.CoverKey = f.liveKey
	return f
}

// pending seeds an upload whose link is still valid, and returns its id and key.
func (f *coverFixture) pending() (uuid.UUID, string) {
	id := uuid.New()
	key := objectkey.Cover(f.eventID, id)
	f.events.PutCoverObject(models.CoverObject{
		ID: id, EventID: f.eventID, Bucket: f.settings.Bucket, ObjectKey: key, DeleteAfter: time.Now().Add(time.Hour),
	})
	return id, key
}

// due seeds a row the sweep may act on, in the bucket given.
func (f *coverFixture) due(bucket, key string) uuid.UUID {
	id := uuid.New()
	f.events.PutCoverObject(models.CoverObject{
		ID: id, EventID: f.eventID, Bucket: bucket, ObjectKey: key, DeleteAfter: time.Now().Add(-time.Minute),
	})
	return id
}

func wantRejection(t *testing.T, err error, reason string) {
	t.Helper()

	rejection, ok := errors.AsType[*service.UploadRejection](err)
	if !ok {
		t.Fatalf("error = %v, want an UploadRejection", err)
	}
	if rejection.Reason != reason {
		t.Errorf("rejection reason = %q, want %q", rejection.Reason, reason)
	}
}

// servedKey is the object a viewer of the event is sent to right now.
func (f *coverFixture) servedKey(t *testing.T) string {
	t.Helper()

	event, err := f.svc.Get(context.Background(), f.eventID, service.Caller{Admin: true})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return strings.TrimPrefix(event.CoverURL, "https://storage.test/download/")
}

func (f *coverFixture) wantLiveCoverUntouched(t *testing.T) {
	t.Helper()

	if f.events.Event.CoverBucket != "older-bucket" || f.events.Event.CoverKey != f.liveKey {
		t.Errorf("cover = (%q, %q), want the old cover left in place", f.events.Event.CoverBucket, f.events.Event.CoverKey)
	}
	if got := f.servedKey(t); got != f.liveKey {
		t.Errorf("cover_url names %q, want the old cover %q", got, f.liveKey)
	}
	if len(f.events.Promotions) != 0 {
		t.Errorf("promoted %v, want nothing", f.events.Promotions)
	}
}

func TestACoverKeyIsDerivedFromTheEventAndTheUpload(t *testing.T) {
	eventID, uploadID := uuid.New(), uuid.New()

	want := "events/" + eventID.String() + "/covers/" + uploadID.String() + ".jpg"
	if got := objectkey.Cover(eventID, uploadID); got != want {
		t.Errorf("Cover() = %q, want %q", got, want)
	}
}

func TestRequestCover(t *testing.T) {
	t.Run("signs a PUT to a key of its own and records the upload", func(t *testing.T) {
		f := newCoverFixture(t)

		cover, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash)
		if err != nil {
			t.Fatalf("RequestCover: %v", err)
		}

		key := objectkey.Cover(f.eventID, cover.UploadID)
		if !strings.HasSuffix(cover.Upload.URL, "/"+key) {
			t.Errorf("url = %q, want it to name %q", cover.Upload.URL, key)
		}
		if !reflect.DeepEqual(f.blobs.PresignedSizes, []int64{2048}) {
			t.Errorf("signed sizes = %v, want [2048]", f.blobs.PresignedSizes)
		}
		if !reflect.DeepEqual(f.blobs.SignedBuckets, []string{f.settings.Bucket}) {
			t.Errorf("signed buckets = %v, want [%s]", f.blobs.SignedBuckets, f.settings.Bucket)
		}

		row, held := f.events.CoverObjects[cover.UploadID]
		if !held {
			t.Fatal("no cover_objects row was recorded for the upload")
		}
		if row.EventID != f.eventID || row.Bucket != f.settings.Bucket || row.ObjectKey != key {
			t.Errorf("row = %+v", row)
		}
	})

	t.Run("keeps the row until ten minutes after the link has expired", func(t *testing.T) {
		f := newCoverFixture(t)

		if _, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash); err != nil {
			t.Fatalf("RequestCover: %v", err)
		}

		want := []time.Duration{f.settings.UploadURLTTL + 10*time.Minute}
		if !reflect.DeepEqual(f.events.CoverUploadTTLs, want) {
			t.Errorf("row lifetimes = %v, want %v", f.events.CoverUploadTTLs, want)
		}
	})

	t.Run("never hands out the same key twice", func(t *testing.T) {
		f := newCoverFixture(t).withCover()

		first, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash)
		if err != nil {
			t.Fatalf("RequestCover: %v", err)
		}
		second, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash)
		if err != nil {
			t.Fatalf("RequestCover: %v", err)
		}
		if first.UploadID == second.UploadID || first.Upload.URL == second.Upload.URL {
			t.Errorf("two requests shared an upload: %v and %v", first.Upload.URL, second.Upload.URL)
		}
	})

	t.Run("accepts exactly the maximum size", func(t *testing.T) {
		f := newCoverFixture(t)
		if _, err := f.svc.RequestCover(context.Background(), f.eventID, f.settings.MaxUploadBytes, coverHash); err != nil {
			t.Fatalf("RequestCover at the limit: %v", err)
		}
	})

	for name, size := range map[string]int64{
		"an empty file":       0,
		"a negative size":     -1,
		"over the size limit": testutil.EventsSettings().MaxUploadBytes + 1,
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			f := newCoverFixture(t)

			_, err := f.svc.RequestCover(context.Background(), f.eventID, size, coverHash)
			if !errors.Is(err, service.ErrInvalidCover) {
				t.Fatalf("error = %v, want ErrInvalidCover", err)
			}
			if len(f.blobs.PresignedSizes) != 0 || len(f.events.CoverObjects) != 0 {
				t.Errorf("signed %v and stored %v for a refused size", f.blobs.PresignedSizes, f.events.CoverObjects)
			}
		})
	}

	for name, hash := range map[string]string{
		"a missing hash":             "",
		"a hash of the wrong length": hashOf("cover")[:40] + "====",
		"a hash that is not base64":  strings.Repeat("!", 44),
		"a hash without its padding": strings.TrimRight(coverHash, "="),
		"a hash with a line break":   coverHash[:20] + "\n" + coverHash[20:],
		// B sets the two bits a 32-byte digest leaves unused in its last symbol.
		"a non-canonical final symbol": coverHash[:42] + "B=",
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			f := newCoverFixture(t)

			_, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, hash)
			if !errors.Is(err, service.ErrInvalidCover) {
				t.Fatalf("error = %v, want ErrInvalidCover", err)
			}
			if len(f.blobs.PresignedSizes) != 0 || len(f.events.CoverObjects) != 0 {
				t.Errorf("signed %v and stored %v for a refused hash", f.blobs.PresignedSizes, f.events.CoverObjects)
			}
		})
	}

	t.Run("an unknown event is a not-found", func(t *testing.T) {
		f := newCoverFixture(t)

		_, err := f.svc.RequestCover(context.Background(), uuid.New(), 2048, coverHash)
		if !errors.Is(err, service.ErrEventNotFound) {
			t.Fatalf("error = %v, want ErrEventNotFound", err)
		}
		if len(f.blobs.PresignedSizes) != 0 || len(f.events.CoverObjects) != 0 {
			t.Errorf("signed %v and stored %v for an unknown event", f.blobs.PresignedSizes, f.events.CoverObjects)
		}
	})

	t.Run("signs nothing when the row cannot be recorded", func(t *testing.T) {
		f := newCoverFixture(t)
		failure := errors.New("connection refused")
		f.events.CoverRowErr = failure

		if _, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash); !errors.Is(err, failure) {
			t.Fatalf("error = %v, want the insert failure", err)
		}
		if len(f.blobs.PresignedSizes) != 0 {
			t.Errorf("signed %v with no row to sweep the object by", f.blobs.PresignedSizes)
		}
	})

	t.Run("a failed presign leaves only a row the sweep will remove", func(t *testing.T) {
		f := newCoverFixture(t).withCover()
		failure := errors.New("no credentials")
		f.blobs.PresignErr = failure

		if _, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash); !errors.Is(err, failure) {
			t.Fatalf("error = %v, want the signing failure", err)
		}
		for id, row := range f.events.CoverObjects {
			if row.DeleteAfter.IsZero() {
				t.Errorf("row %s is never due", id)
			}
		}
		if f.events.Event.CoverKey != f.liveKey {
			t.Errorf("cover key = %q, want the old cover", f.events.Event.CoverKey)
		}
	})
}

func TestAReplacementIsNotServedBeforeItIsConfirmed(t *testing.T) {
	f := newCoverFixture(t).withCover()

	cover, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash)
	if err != nil {
		t.Fatalf("RequestCover: %v", err)
	}

	if key := objectkey.Cover(f.eventID, cover.UploadID); key == f.liveKey {
		t.Fatalf("the replacement was signed to the live key %q", key)
	}
	if got := f.servedKey(t); got != f.liveKey {
		t.Errorf("cover_url names %q while the replacement is unconfirmed, want %q", got, f.liveKey)
	}
}

func TestAnAbandonedReplacementLeavesTheOldCoverServed(t *testing.T) {
	f := newCoverFixture(t).withCover()

	// Asked for twice and never confirmed: the admin gave up, then gave up again.
	var abandoned []string
	for range 2 {
		cover, err := f.svc.RequestCover(context.Background(), f.eventID, 2048, coverHash)
		if err != nil {
			t.Fatalf("RequestCover: %v", err)
		}
		abandoned = append(abandoned, objectkey.Cover(f.eventID, cover.UploadID))

		// Their links have since expired.
		row := f.events.CoverObjects[cover.UploadID]
		row.DeleteAfter = time.Now().Add(-time.Minute)
		f.events.PutCoverObject(row)
	}

	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	f.wantLiveCoverUntouched(t)
	slices.Sort(abandoned)
	got := slices.Sorted(slices.Values(f.blobs.Deleted))
	if !slices.Equal(got, abandoned) {
		t.Errorf("deleted %v, want only the abandoned uploads %v", got, abandoned)
	}
}

func TestCompleteCoverRecordsAnAcceptedImage(t *testing.T) {
	f := newCoverFixture(t)
	uploadID, key := f.pending()

	event, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)
	if err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	if f.events.Event.CoverBucket != f.settings.Bucket || f.events.Event.CoverKey != key {
		t.Errorf("cover = (%q, %q), want (%q, %q)", f.events.Event.CoverBucket, f.events.Event.CoverKey, f.settings.Bucket, key)
	}
	if event.CoverURL != "https://storage.test/download/"+key {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	if len(f.events.CoverObjects) != 0 {
		t.Errorf("rows left behind: %+v", f.events.CoverObjects)
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v from an accepted upload", f.blobs.Deleted)
	}
}

func TestCompleteCoverSchedulesTheCoverItReplaced(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, key := f.pending()
	var statted, read []string
	f.blobs.StatErrOnCall = func(_ int, statKey string) error {
		statted = append(statted, statKey)
		return nil
	}
	f.blobs.PrefixOnCall = func(_ int, readKey string) ([]byte, bool) {
		read = append(read, readKey)
		return nil, false
	}

	event, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)
	if err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	if want := []string{key}; !reflect.DeepEqual(statted, want) || !reflect.DeepEqual(read, want) {
		t.Errorf("statted %v and read %v, want only the upload", statted, read)
	}
	if event.CoverURL != "https://storage.test/download/"+key {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v inline, want the sweep to do it", f.blobs.Deleted)
	}

	if len(f.events.CoverObjects) != 1 {
		t.Fatalf("rows = %+v, want one for the old cover", f.events.CoverObjects)
	}
	for _, row := range f.events.CoverObjects {
		// From the bucket the old cover was stored in, which is not the configured one.
		if row.Bucket != "older-bucket" || row.ObjectKey != f.liveKey {
			t.Errorf("old cover's row = %+v", row)
		}
	}
}

// The replaced cover's link was signed before this completion, so once the link's
// lifetime has passed nothing can write the object back after the sweep removes it.
func TestAReplacedCoverIsKeptUntilItsUploadLinkHasExpired(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, _ := f.pending()

	if _, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID); err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	for _, row := range f.events.CoverObjects {
		if row.DeleteAfter.Before(time.Now().Add(f.settings.UploadURLTTL)) {
			t.Errorf("the old cover falls due at %v, before a link signed just now expires", row.DeleteAfter)
		}
	}
	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}
	if len(f.blobs.Deleted) != 0 || len(f.events.CoverObjects) != 1 {
		t.Errorf("deleted %v and left rows %+v, want the old cover kept", f.blobs.Deleted, f.events.CoverObjects)
	}
}

func TestARetryAfterSuccessReturnsTheEventAndChangesNothing(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, key := f.pending()

	if _, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID); err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}
	rows := len(f.events.CoverObjects)
	stats := f.blobs.StatCalls

	event, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)
	if err != nil {
		t.Fatalf("the retry: %v", err)
	}

	if event.CoverURL != "https://storage.test/download/"+key {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	if len(f.events.Promotions) != 1 || len(f.events.CoverObjects) != rows {
		t.Errorf("the retry promoted %v and left %d rows, want one promotion and %d rows", f.events.Promotions, len(f.events.CoverObjects), rows)
	}
	if f.blobs.StatCalls != stats || len(f.blobs.Deleted) != 0 {
		t.Errorf("the retry reached storage: %d stats, deleted %v", f.blobs.StatCalls-stats, f.blobs.Deleted)
	}
}

// Two completions of one upload both pass the gate. The one that loses the lock
// finds the work done, which is a success rather than a missing upload.
func TestTwoCompletionsOfOneUploadBothSucceed(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, key := f.pending()
	f.blobs.PrefixOnCall = func(call int, _ string) ([]byte, bool) {
		if call == 1 {
			if _, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID); err != nil {
				t.Errorf("the other completion: %v", err)
			}
		}
		return pngHead, true
	}

	event, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)
	if err != nil {
		t.Fatalf("the completion that lost: %v", err)
	}

	if event.CoverURL != "https://storage.test/download/"+key {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	if len(f.events.Promotions) != 1 || len(f.events.CoverObjects) != 1 {
		t.Errorf("promotions = %v and rows = %+v, want one of each", f.events.Promotions, f.events.CoverObjects)
	}
}

// The other completion commits after this one read the event and before it looks
// for the row, so the row is gone because the upload is already the cover.
func TestACompletionOvertakenByItsOwnRetryStillSucceeds(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, key := f.pending()
	overtaken := false
	f.events.OnFindCoverUpload = func() {
		if overtaken {
			return
		}
		overtaken = true
		if _, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID); err != nil {
			t.Errorf("the other completion: %v", err)
		}
	}

	event, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)
	if err != nil {
		t.Fatalf("the overtaken completion: %v", err)
	}

	if event.CoverURL != "https://storage.test/download/"+key {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	if len(f.events.Promotions) != 1 {
		t.Errorf("promotions = %v, want one", f.events.Promotions)
	}
}

func TestCompleteCoverOfAnEventDeletedBeforeTheRowLookupIsANotFound(t *testing.T) {
	f := newCoverFixture(t)
	f.events.OnFindCoverUpload = func() { f.events.Event = nil }

	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uuid.New())

	if !errors.Is(err, service.ErrEventNotFound) {
		t.Fatalf("error = %v, want ErrEventNotFound", err)
	}
}

// The upload that commits last is the cover, and the one it displaced is removed.
func TestTheLastCompletionToCommitWins(t *testing.T) {
	f := newCoverFixture(t)
	slow, slowKey := f.pending()
	fast, fastKey := f.pending()
	f.blobs.PrefixOnCall = func(call int, _ string) ([]byte, bool) {
		if call == 1 {
			if _, err := f.svc.CompleteCover(context.Background(), f.eventID, fast); err != nil {
				t.Errorf("the other completion: %v", err)
			}
		}
		return pngHead, true
	}

	if _, err := f.svc.CompleteCover(context.Background(), f.eventID, slow); err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	if f.events.Event.CoverKey != slowKey {
		t.Errorf("cover key = %q, want the last to commit %q", f.events.Event.CoverKey, slowKey)
	}
	if len(f.events.CoverObjects) != 1 {
		t.Fatalf("rows = %+v, want one for the displaced upload", f.events.CoverObjects)
	}
	for _, row := range f.events.CoverObjects {
		if row.ObjectKey != fastKey {
			t.Errorf("scheduled %q, want %q", row.ObjectKey, fastKey)
		}
	}
}

func TestCompleteCoverAnswersNotUploadedWithoutAUsableRow(t *testing.T) {
	tests := []struct {
		name string
		seed func(*coverFixture) uuid.UUID
	}{
		{"an unknown upload", func(*coverFixture) uuid.UUID { return uuid.New() }},
		{"an expired upload", func(f *coverFixture) uuid.UUID {
			id, key := f.pending()
			f.events.PutCoverObject(models.CoverObject{
				ID: id, EventID: f.eventID, Bucket: f.settings.Bucket, ObjectKey: key, DeleteAfter: time.Now().Add(-time.Second),
			})
			return id
		}},
		{"another event's upload", func(f *coverFixture) uuid.UUID {
			id := uuid.New()
			f.events.PutCoverObject(models.CoverObject{
				ID: id, EventID: uuid.New(), Bucket: f.settings.Bucket, ObjectKey: "events/other/covers/x.jpg",
				DeleteAfter: time.Now().Add(time.Hour),
			})
			return id
		}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newCoverFixture(t).withCover()
			uploadID := test.seed(f)
			before := maps.Clone(f.events.CoverObjects)

			_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

			wantRejection(t, err, "not_uploaded")
			f.wantLiveCoverUntouched(t)
			if f.blobs.StatCalls != 0 || len(f.blobs.Deleted) != 0 {
				t.Errorf("reached storage: %d stats, deleted %v", f.blobs.StatCalls, f.blobs.Deleted)
			}
			if !reflect.DeepEqual(f.events.CoverObjects, before) {
				t.Errorf("rows = %+v, want them unchanged", f.events.CoverObjects)
			}
		})
	}
}

func TestCompleteCoverOfAnUnknownEventIsANotFound(t *testing.T) {
	f := newCoverFixture(t)
	uploadID, _ := f.pending()

	_, err := f.svc.CompleteCover(context.Background(), uuid.New(), uploadID)
	if !errors.Is(err, service.ErrEventNotFound) {
		t.Fatalf("error = %v, want ErrEventNotFound", err)
	}
	if f.blobs.StatCalls != 0 || len(f.blobs.Deleted) != 0 {
		t.Errorf("touched storage for an unknown event: %d stats, deleted %v", f.blobs.StatCalls, f.blobs.Deleted)
	}
}

// The admin can retry the same link, and the previous cover is still good.
func TestCompleteCoverOfAMissingObjectLeavesTheLinkRetryable(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, key := f.pending()
	before := f.events.CoverObjects[uploadID]
	f.blobs.StatErr = interfaces.ErrObjectNotFound

	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

	wantRejection(t, err, "not_uploaded")
	f.wantLiveCoverUntouched(t)
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", f.blobs.Deleted)
	}
	if got := f.events.CoverObjects[uploadID]; !reflect.DeepEqual(got, before) {
		t.Errorf("row = %+v, want it untouched: %+v", got, before)
	}

	f.blobs.StatErr = nil
	if _, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID); err != nil {
		t.Fatalf("the retry once the object landed: %v", err)
	}
	if f.events.Event.CoverKey != key {
		t.Errorf("cover key = %q, want %q", f.events.Event.CoverKey, key)
	}
}

func TestARejectedUploadKeepsTheCoverAndItsCleanupDeadline(t *testing.T) {
	tests := []struct {
		name   string
		spoil  func(*testutil.FakeBlobs)
		reason string
	}{
		{
			name:   "too large",
			spoil:  func(b *testutil.FakeBlobs) { b.StatSize = testutil.EventsSettings().MaxUploadBytes + 1 },
			reason: "too_large",
		},
		{
			name:   "not an image",
			spoil:  func(b *testutil.FakeBlobs) { b.Prefix = zipHead },
			reason: "unsupported_format",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newCoverFixture(t).withCover()
			uploadID, key := f.pending()
			deadline := f.events.CoverObjects[uploadID].DeleteAfter
			otherID, _ := f.pending()
			other := f.events.CoverObjects[otherID]
			test.spoil(f.blobs)

			_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

			wantRejection(t, err, test.reason)
			f.wantLiveCoverUntouched(t)
			// Its link can still write the object, so the row stays until the link is dead.
			kept := slices.DeleteFunc(slices.Collect(maps.Values(f.events.CoverObjects)), func(row models.CoverObject) bool {
				return row.ObjectKey != key
			})
			if len(kept) != 1 || !kept[0].DeleteAfter.Equal(deadline) {
				t.Fatalf("rows for the rejected object = %+v, want one due at %v", kept, deadline)
			}
			if got := f.events.CoverObjects[otherID]; !reflect.DeepEqual(got, other) {
				t.Errorf("another upload's row changed: %+v, want %+v", got, other)
			}
			if len(f.blobs.Deleted) != 0 {
				t.Errorf("deleted %v inline, want the sweep to do it", f.blobs.Deleted)
			}
		})
	}
}

// Bytes that pass on a later look must not turn a refused upload into the cover.
func TestARejectedUploadCanNeverBeConfirmed(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, _ := f.pending()
	f.blobs.Prefix = zipHead
	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)
	wantRejection(t, err, "unsupported_format")

	f.blobs.Prefix = pngHead
	_, err = f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

	wantRejection(t, err, "not_uploaded")
	f.wantLiveCoverUntouched(t)
}

// The verdict is still the admin's to hear when the row cannot be marked, and the
// row falls due by itself when its link has expired.
func TestARejectionStandsWhenTheRowCannotBeMarked(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, _ := f.pending()
	f.blobs.PrefixOnCall = func(int, string) ([]byte, bool) {
		f.events.CoverRowErr = errors.New("connection refused")
		return zipHead, true
	}

	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

	wantRejection(t, err, "unsupported_format")
}

func TestCompleteCoverOfAnUploadThatExpiresDuringTheCheckIsNotUploaded(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, _ := f.pending()
	f.blobs.PrefixOnCall = func(int, string) ([]byte, bool) {
		row := f.events.CoverObjects[uploadID]
		row.DeleteAfter = time.Now().Add(-time.Second)
		f.events.PutCoverObject(row)
		return pngHead, true
	}

	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

	wantRejection(t, err, "not_uploaded")
	f.wantLiveCoverUntouched(t)
}

func TestCompleteCoverOfAnEventDeletedMeanwhileLeavesTheRowForTheSweep(t *testing.T) {
	f := newCoverFixture(t)
	uploadID, _ := f.pending()
	f.blobs.PrefixOnCall = func(int, string) ([]byte, bool) {
		f.events.Event = nil
		return pngHead, true
	}

	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

	if !errors.Is(err, service.ErrEventNotFound) {
		t.Fatalf("error = %v, want ErrEventNotFound", err)
	}
	if _, held := f.events.CoverObjects[uploadID]; !held {
		t.Error("the upload's row is gone, so nothing would remove its object")
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v inline, want the sweep to do it", f.blobs.Deleted)
	}
}

func TestCompleteCoverStorageFailuresAreNotRejections(t *testing.T) {
	failure := errors.New("storage is unreachable")

	for name, breakIt := range map[string]func(*testutil.FakeBlobs){
		"the lookup fails": func(b *testutil.FakeBlobs) { b.StatErr = failure },
		"the read fails":   func(b *testutil.FakeBlobs) { b.PrefixErr = failure },
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoverFixture(t).withCover()
			uploadID, _ := f.pending()
			before := f.events.CoverObjects[uploadID]
			breakIt(f.blobs)

			_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

			if !errors.Is(err, failure) || errors.Is(err, service.ErrUploadRejected) {
				t.Fatalf("error = %v, want the storage failure and no rejection", err)
			}
			f.wantLiveCoverUntouched(t)
			if got := f.events.CoverObjects[uploadID]; !reflect.DeepEqual(got, before) {
				t.Errorf("row = %+v, want it untouched", got)
			}
		})
	}
}

// A failed promotion decided nothing, so the upload can still be confirmed.
func TestCompleteCoverKeepsTheRowWhenThePromotionFails(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, _ := f.pending()
	failure := errors.New("connection refused")
	f.events.PromoteErr = failure

	_, err := f.svc.CompleteCover(context.Background(), f.eventID, uploadID)

	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the promotion failure", err)
	}
	if _, held := f.events.CoverObjects[uploadID]; !held {
		t.Error("the upload's row is gone")
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", f.blobs.Deleted)
	}
}

func TestSweepDeletesDueObjectsThenTheirRows(t *testing.T) {
	f := newCoverFixture(t).withCover()
	dueID := f.due("older-bucket", "events/x/covers/due.jpg")
	waitingID, waitingKey := f.pending()

	swept, err := f.svc.SweepCoverObjects(context.Background())
	if err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	if swept != 1 {
		t.Errorf("swept = %d, want 1", swept)
	}
	// From the bucket the row names, which is not the configured one.
	if got := f.blobs.DeletedFrom["older-bucket"]; !reflect.DeepEqual(got, []string{"events/x/covers/due.jpg"}) {
		t.Errorf("deleted from older-bucket: %v", got)
	}
	if _, held := f.events.CoverObjects[dueID]; held {
		t.Error("the due row survived its object")
	}
	if _, held := f.events.CoverObjects[waitingID]; !held || slices.Contains(f.blobs.Deleted, waitingKey) {
		t.Errorf("an upload whose link is still valid was swept: deleted %v", f.blobs.Deleted)
	}
}

func TestSweepKeepsTheRowOfAFailedDeleteAndCarriesOn(t *testing.T) {
	f := newCoverFixture(t)
	failedID := f.due(f.settings.Bucket, "events/x/covers/failed.jpg")
	otherID := f.due(f.settings.Bucket, "events/x/covers/other.jpg")
	f.blobs.DeleteErrOnKey = map[string]error{"events/x/covers/failed.jpg": errors.New("storage is unreachable")}

	swept, err := f.svc.SweepCoverObjects(context.Background())
	if err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	if swept != 1 {
		t.Errorf("swept = %d, want 1", swept)
	}
	if _, held := f.events.CoverObjects[failedID]; !held {
		t.Error("the row of an object still in storage was removed")
	}
	if _, held := f.events.CoverObjects[otherID]; held {
		t.Error("one failure stopped the rest of the batch")
	}

}

func TestSweepRetriesAFailedDeleteOnlyAfterItsDelay(t *testing.T) {
	f := newCoverFixture(t)
	const key = "events/x/covers/failed.jpg"
	id := f.due(f.settings.Bucket, key)
	deadline := f.events.CoverObjects[id].DeleteAfter
	f.blobs.DeleteErrOnKey = map[string]error{key: errors.New("storage is unreachable")}
	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}
	f.blobs.DeleteErrOnKey = nil

	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("the next tick: %v", err)
	}
	row, held := f.events.CoverObjects[id]
	if !held {
		t.Fatal("the next tick retried a delete that was told to wait")
	}
	if row.RetryAfter == nil || !row.RetryAfter.After(time.Now()) {
		t.Errorf("retry_after = %v, want a time in the future", row.RetryAfter)
	}
	if !row.DeleteAfter.Equal(deadline) {
		t.Errorf("delete_after moved to %v, want %v", row.DeleteAfter, deadline)
	}

	passed := time.Now().Add(-time.Second)
	row.RetryAfter = &passed
	f.events.PutCoverObject(row)
	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("the tick after the delay: %v", err)
	}
	if _, held := f.events.CoverObjects[id]; held {
		t.Error("the delete was not retried after its delay")
	}
}

// The delete can use up what is left of the pass, and the hold still has to land.
func TestAFailedDeleteIsHeldBackWhenThePassRunsOutOfTime(t *testing.T) {
	f := newCoverFixture(t)
	const key = "events/x/covers/failed.jpg"
	id := f.due(f.settings.Bucket, key)
	f.blobs.DeleteErrOnKey = map[string]error{key: context.DeadlineExceeded}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.blobs.OnDelete = cancel

	if _, err := f.svc.SweepCoverObjects(ctx); err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	if row := f.events.CoverObjects[id]; row.RetryAfter == nil {
		t.Error("the failed delete was not held back, so the next tick would try it again")
	}
}

// A whole batch of objects that cannot be deleted must not hide the row behind it.
func TestAFullBatchOfFailedDeletesDoesNotBlockTheRowsBehindIt(t *testing.T) {
	f := newCoverFixture(t)
	f.blobs.DeleteErrOnKey = map[string]error{}
	for i := range 100 {
		key := fmt.Sprintf("events/x/covers/stuck-%d.jpg", i)
		f.blobs.DeleteErrOnKey[key] = errors.New("storage is unreachable")
		f.events.PutCoverObject(models.CoverObject{
			ID: uuid.New(), EventID: f.eventID, Bucket: f.settings.Bucket, ObjectKey: key, DeleteAfter: time.Now().Add(-time.Hour),
		})
	}
	healthy := f.due(f.settings.Bucket, "events/x/covers/healthy.jpg")

	for range 2 {
		if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
			t.Fatalf("SweepCoverObjects: %v", err)
		}
	}

	if _, held := f.events.CoverObjects[healthy]; held {
		t.Error("the row behind the failed batch was never reached")
	}
}

func TestSweepCarriesOnWhenAFailedDeleteCannotBeHeldBack(t *testing.T) {
	f := newCoverFixture(t)
	f.due(f.settings.Bucket, "events/x/covers/failed.jpg")
	otherID := f.due(f.settings.Bucket, "events/x/covers/other.jpg")
	f.blobs.DeleteErrOnKey = map[string]error{"events/x/covers/failed.jpg": errors.New("storage is unreachable")}
	f.events.DeferErr = errors.New("connection refused")

	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	if _, held := f.events.CoverObjects[otherID]; held {
		t.Error("a failed hold stopped the rest of the batch")
	}
}

func TestSweepCountsAMissingObjectAsDeleted(t *testing.T) {
	f := newCoverFixture(t)
	id := f.due(f.settings.Bucket, "events/x/covers/gone.jpg")
	f.blobs.DeleteErrOnKey = map[string]error{"events/x/covers/gone.jpg": interfaces.ErrObjectNotFound}

	swept, err := f.svc.SweepCoverObjects(context.Background())
	if err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	if swept != 1 {
		t.Errorf("swept = %d, want 1", swept)
	}
	if _, held := f.events.CoverObjects[id]; held {
		t.Error("the row of an object already gone was kept")
	}
}

// The object belongs to the event, so only the stale row goes: replacing the cover
// or deleting the event is what removes it.
func TestSweepNeverDeletesALiveCover(t *testing.T) {
	f := newCoverFixture(t).withCover()
	id := f.due("older-bucket", f.liveKey)

	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}

	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, the event's live cover", f.blobs.Deleted)
	}
	if _, held := f.events.CoverObjects[id]; held {
		t.Error("a stale row would be read again on every tick")
	}
}

func TestSweepIsBoundedAndWorksDownABacklog(t *testing.T) {
	f := newCoverFixture(t)
	const rows = 150
	for i := range rows {
		f.due(f.settings.Bucket, fmt.Sprintf("events/x/covers/%d.jpg", i))
	}

	swept, err := f.svc.SweepCoverObjects(context.Background())
	if err != nil {
		t.Fatalf("SweepCoverObjects: %v", err)
	}
	if swept != 100 || len(f.events.CoverObjects) != rows-100 {
		t.Errorf("swept %d and left %d rows, want 100 and %d", swept, len(f.events.CoverObjects), rows-100)
	}

	if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
		t.Fatalf("the next tick: %v", err)
	}
	if len(f.events.CoverObjects) != 0 {
		t.Errorf("%d rows left after the second tick", len(f.events.CoverObjects))
	}
}

func TestASecondSweepIsHarmless(t *testing.T) {
	f := newCoverFixture(t)
	f.due(f.settings.Bucket, "events/x/covers/due.jpg")

	for range 2 {
		if _, err := f.svc.SweepCoverObjects(context.Background()); err != nil {
			t.Fatalf("SweepCoverObjects: %v", err)
		}
	}

	if len(f.blobs.Deleted) != 1 {
		t.Errorf("deleted %v, want the object once", f.blobs.Deleted)
	}
}

func TestSweepReportsAFailedListing(t *testing.T) {
	f := newCoverFixture(t)
	failure := errors.New("connection refused")
	f.events.CoverRowErr = failure

	if _, err := f.svc.SweepCoverObjects(context.Background()); !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the listing failure", err)
	}
}

// A tick that fails on the photos still owes the covers their sweep.
func TestTheReconcilerSweepsCoversEvenWhenThePhotoPassFails(t *testing.T) {
	eventID := uuid.New()
	sweeping := make(chan struct{})
	calls := 0
	events := &testutil.FakeEvents{OnListDue: func() {
		// The second listing proves the first tick's sweep ran to its end.
		if calls++; calls == 2 {
			close(sweeping)
		}
	}}
	events.PutCoverObject(models.CoverObject{
		ID: uuid.New(), EventID: eventID, Bucket: "test-bucket", ObjectKey: "events/x/covers/due.jpg",
		DeleteAfter: time.Now().Add(-time.Minute),
	})
	blobs := &testutil.FakeBlobs{}
	settings := testutil.EventsSettings()
	settings.ReconcileInterval = time.Millisecond
	svc, err := service.NewEventService(
		events, &testutil.FakePhotos{StaleErr: errors.New("connection refused")}, &testutil.FakeFaces{},
		&testutil.FakeResults{}, blobs, &testutil.FakeJobs{}, settings,
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	join := svc.StartReconciler(ctx)
	select {
	case <-sweeping:
	case <-time.After(5 * time.Second):
		t.Error("the reconciler never swept the covers")
	}
	cancel()
	join()

	if !slices.Equal(blobs.Deleted, []string{"events/x/covers/due.jpg"}) {
		t.Errorf("deleted %v", blobs.Deleted)
	}
}

func TestListSignsACoverOnlyForEventsWithOne(t *testing.T) {
	f := newCoverFixture(t)
	covered := models.Event{ID: uuid.New(), CoverBucket: "cover-bucket", CoverKey: "events/a/covers/b.jpg"}
	f.events.Listed = []models.Event{covered, {ID: uuid.New()}}

	events, _, err := f.svc.List(context.Background(), service.Caller{Admin: true}, "", service.Page{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if want := "https://storage.test/download/events/a/covers/b.jpg"; events[0].CoverURL != want {
		t.Errorf("covered event's url = %q, want %q", events[0].CoverURL, want)
	}
	if events[1].CoverURL != "" {
		t.Errorf("event without a cover has url %q", events[1].CoverURL)
	}
	if !reflect.DeepEqual(f.blobs.SignedBuckets, []string{"cover-bucket"}) {
		t.Errorf("signed buckets = %v, want only the cover's own", f.blobs.SignedBuckets)
	}
}

func TestGetSignsACoverOnlyWhenTheEventHasOne(t *testing.T) {
	f := newCoverFixture(t)

	event, err := f.svc.Get(context.Background(), f.eventID, service.Caller{Admin: true})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if event.CoverURL != "" {
		t.Errorf("event without a cover has url %q", event.CoverURL)
	}

	f.withCover()
	event, err = f.svc.Get(context.Background(), f.eventID, service.Caller{Admin: true})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if want := "https://storage.test/download/" + f.liveKey; event.CoverURL != want {
		t.Errorf("cover_url = %q, want %q", event.CoverURL, want)
	}
}

func TestAReadFailsWhenACoverCannotBeSigned(t *testing.T) {
	failure := errors.New("no credentials")

	t.Run("List", func(t *testing.T) {
		f := newCoverFixture(t)
		f.events.Listed = []models.Event{{ID: uuid.New(), CoverBucket: "b", CoverKey: "k"}}
		f.blobs.PresignErr = failure

		if _, _, err := f.svc.List(context.Background(), service.Caller{Admin: true}, "", service.Page{}); !errors.Is(err, failure) {
			t.Fatalf("error = %v, want the signing failure", err)
		}
	})

	t.Run("Get", func(t *testing.T) {
		f := newCoverFixture(t).withCover()
		f.blobs.PresignErr = failure

		if _, err := f.svc.Get(context.Background(), f.eventID, service.Caller{Admin: true}); !errors.Is(err, failure) {
			t.Fatalf("error = %v, want the signing failure", err)
		}
	})

	t.Run("an event without a cover signs nothing, so cannot fail", func(t *testing.T) {
		f := newCoverFixture(t)
		f.blobs.PresignErr = failure

		if _, err := f.svc.Get(context.Background(), f.eventID, service.Caller{Admin: true}); err != nil {
			t.Fatalf("Get: %v", err)
		}
	})
}

func TestDeleteEventWithNoCoverOrPhotosDeletesNoObjects(t *testing.T) {
	f := newCoverFixture(t)

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", f.blobs.Deleted)
	}
	if len(f.events.CoverObjects) != 0 {
		t.Errorf("rows = %+v, want none for an event with no cover", f.events.CoverObjects)
	}
}

// The cover's link can write the object again after the inline delete.
func TestDeleteEventKeepsTrackOfTheCoverUntilItsUploadLinkHasExpired(t *testing.T) {
	f := newCoverFixture(t).withCover()

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	if len(f.events.CoverObjects) != 1 {
		t.Fatalf("rows = %+v, want one for the deleted event's cover", f.events.CoverObjects)
	}
	for _, row := range f.events.CoverObjects {
		if row.Bucket != "older-bucket" || row.ObjectKey != f.liveKey {
			t.Errorf("row = %+v, want the cover the event held", row)
		}
		if row.DeleteAfter.Before(time.Now().Add(f.settings.UploadURLTTL)) {
			t.Errorf("the cover falls due at %v, before a link signed just now expires", row.DeleteAfter)
		}
	}
}

func TestDeleteEventRemovesTheCoverFromTheBucketItWasStoredIn(t *testing.T) {
	f := newCoverFixture(t).withCover()

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	if got := f.blobs.DeletedFrom["older-bucket"]; !reflect.DeepEqual(got, []string{f.liveKey}) {
		t.Errorf("deleted from older-bucket: %v, want [%s]", got, f.liveKey)
	}
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; len(got) != 0 {
		t.Errorf("deleted from the configured bucket: %v, want nothing", got)
	}
}

func TestDeleteEventBatchesTheCoverWithThePhotos(t *testing.T) {
	f := newCoverFixture(t)
	f.events.Event.CoverBucket = testutil.PhotoBucket
	f.events.Event.CoverKey = f.liveKey
	f.events.Keys = []string{"events/x/a.jpg"}

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	got := f.blobs.DeletedFrom[testutil.PhotoBucket]
	if len(got) != 2 || !slices.Contains(got, f.liveKey) || !slices.Contains(got, "events/x/a.jpg") {
		t.Errorf("deleted %v, want the photo and the cover in one bucket", got)
	}
	if f.blobs.DeleteManyCalls != 1 {
		t.Errorf("sent %d batches, want 1", f.blobs.DeleteManyCalls)
	}
}

// A link signed before the delete can still land an object, so the sweep needs the
// row to outlive the event.
func TestDeleteEventLeavesPendingUploadsForTheSweep(t *testing.T) {
	f := newCoverFixture(t).withCover()
	uploadID, key := f.pending()

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	if _, held := f.events.CoverObjects[uploadID]; !held {
		t.Error("the pending upload's row went with the event")
	}
	if slices.Contains(f.blobs.Deleted, key) {
		t.Errorf("deleted the pending upload %q inline", key)
	}
}

func TestDeleteEventOfAMissingEventDeletesNoObjects(t *testing.T) {
	f := newCoverFixture(t)
	f.events.DeleteErr = interfaces.ErrEventNotFound

	err := f.svc.DeleteEvent(context.Background(), uuid.New())

	if !errors.Is(err, service.ErrEventNotFound) {
		t.Fatalf("error = %v, want ErrEventNotFound", err)
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", f.blobs.Deleted)
	}
}
