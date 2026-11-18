package service_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

var zipHead = []byte{'P', 'K', 0x03, 0x04, 0x14, 0, 0, 0, 0x08, 0, 0, 0}

type coverFixture struct {
	svc      *service.EventService
	events   *testutil.FakeEvents
	blobs    *testutil.FakeBlobs
	eventID  uuid.UUID
	key      string
	settings service.ServiceSettings
}

// newCoverFixture holds one event, with a valid PNG waiting at its cover key.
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
		key: objectkey.Cover(eventID), settings: settings,
	}
}

// withCover gives the event a confirmed cover from an earlier upload.
func (f *coverFixture) withCover() *coverFixture {
	f.events.Event.CoverBucket = "older-bucket"
	f.events.Event.CoverKey = f.key
	return f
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

func TestCoverKeyIsDerivedFromTheEvent(t *testing.T) {
	id := uuid.New()
	if got, want := objectkey.Cover(id), "events/"+id.String()+"/cover.jpg"; got != want {
		t.Errorf("Cover() = %q, want %q", got, want)
	}
}

func TestRequestCover(t *testing.T) {
	t.Run("signs a PUT to the derived key in the configured bucket", func(t *testing.T) {
		f := newCoverFixture(t)

		upload, err := f.svc.RequestCover(context.Background(), f.eventID, 2048)
		if err != nil {
			t.Fatalf("RequestCover: %v", err)
		}
		if !strings.HasSuffix(upload.URL, "/"+f.key) {
			t.Errorf("url = %q, want it to name %q", upload.URL, f.key)
		}
		if !reflect.DeepEqual(f.blobs.PresignedSizes, []int64{2048}) {
			t.Errorf("signed sizes = %v, want [2048]", f.blobs.PresignedSizes)
		}
		if !reflect.DeepEqual(f.blobs.SignedBuckets, []string{f.settings.Bucket}) {
			t.Errorf("signed buckets = %v, want [%s]", f.blobs.SignedBuckets, f.settings.Bucket)
		}
	})

	t.Run("accepts exactly the maximum size", func(t *testing.T) {
		f := newCoverFixture(t)
		if _, err := f.svc.RequestCover(context.Background(), f.eventID, f.settings.MaxUploadBytes); err != nil {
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

			_, err := f.svc.RequestCover(context.Background(), f.eventID, size)
			if !errors.Is(err, service.ErrInvalidCover) {
				t.Fatalf("error = %v, want ErrInvalidCover", err)
			}
			if len(f.blobs.PresignedSizes) != 0 {
				t.Errorf("signed %v for a refused size", f.blobs.PresignedSizes)
			}
		})
	}

	t.Run("an unknown event is a not-found", func(t *testing.T) {
		f := newCoverFixture(t)

		_, err := f.svc.RequestCover(context.Background(), uuid.New(), 2048)
		if !errors.Is(err, service.ErrEventNotFound) {
			t.Fatalf("error = %v, want ErrEventNotFound", err)
		}
		if len(f.blobs.PresignedSizes) != 0 {
			t.Errorf("signed %v for an unknown event", f.blobs.PresignedSizes)
		}
	})
}

func TestCompleteCoverRecordsAnAcceptedImage(t *testing.T) {
	f := newCoverFixture(t)

	event, err := f.svc.CompleteCover(context.Background(), f.eventID)
	if err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	want := []testutil.CoverWrite{{ID: f.eventID, Bucket: f.settings.Bucket, Key: f.key}}
	if !reflect.DeepEqual(f.events.CoverWrites, want) {
		t.Errorf("cover writes = %+v, want %+v", f.events.CoverWrites, want)
	}
	if event.CoverURL != "https://storage.test/download/"+f.key {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v from an accepted upload", f.blobs.Deleted)
	}
}

func TestCompleteCoverOfAnUnknownEventIsANotFound(t *testing.T) {
	f := newCoverFixture(t)

	_, err := f.svc.CompleteCover(context.Background(), uuid.New())
	if !errors.Is(err, service.ErrEventNotFound) {
		t.Fatalf("error = %v, want ErrEventNotFound", err)
	}
	if f.blobs.StatCalls != 0 || len(f.blobs.Deleted) != 0 {
		t.Errorf("touched storage for an unknown event: %d stats, deleted %v", f.blobs.StatCalls, f.blobs.Deleted)
	}
}

// The admin can retry the same link, and the previous cover is still good.
func TestCompleteCoverOfAMissingObjectChangesNothing(t *testing.T) {
	f := newCoverFixture(t).withCover()
	f.blobs.StatErr = interfaces.ErrObjectNotFound

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	wantRejection(t, err, "not_uploaded")
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", f.blobs.Deleted)
	}
	if len(f.events.CoverWrites) != 0 {
		t.Errorf("cover writes = %+v, want none", f.events.CoverWrites)
	}
	if f.events.Event.CoverKey != f.key {
		t.Errorf("cover key = %q, want it left at %q", f.events.Event.CoverKey, f.key)
	}
}

// A re-upload has already overwritten the previous cover, so a rejected one must
// not leave the columns naming the object it deletes.
func TestCompleteCoverRejectsBadObjects(t *testing.T) {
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
			test.spoil(f.blobs)

			_, err := f.svc.CompleteCover(context.Background(), f.eventID)

			wantRejection(t, err, test.reason)
			if !reflect.DeepEqual(f.blobs.Deleted, []string{f.key}) {
				t.Errorf("deleted %v, want [%s]", f.blobs.Deleted, f.key)
			}
			if f.events.Event.CoverBucket != "" || f.events.Event.CoverKey != "" {
				t.Errorf("cover = (%q, %q), want both cleared", f.events.Event.CoverBucket, f.events.Event.CoverKey)
			}
		})
	}
}

// Deleting after a failed clear would leave cover_url naming nothing, with no
// object left for a retry to judge.
func TestCompleteCoverKeepsTheObjectWhenTheColumnsCannotBeCleared(t *testing.T) {
	f := newCoverFixture(t).withCover()
	f.blobs.Prefix = zipHead
	f.events.CoverErr = errors.New("connection refused")

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	if err == nil || errors.Is(err, service.ErrUploadRejected) {
		t.Fatalf("error = %v, want an internal failure", err)
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want the object kept for a retry", f.blobs.Deleted)
	}
}

func TestCompleteCoverRejectedWhileTheEventIsDeletedStillRemovesTheObject(t *testing.T) {
	f := newCoverFixture(t)
	f.blobs.Prefix = zipHead
	f.events.CoverErr = interfaces.ErrEventNotFound

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	wantRejection(t, err, "unsupported_format")
	if !reflect.DeepEqual(f.blobs.Deleted, []string{f.key}) {
		t.Errorf("deleted %v, want [%s]", f.blobs.Deleted, f.key)
	}
}

func TestCompleteCoverOfAnEventDeletedMeanwhileRemovesTheObject(t *testing.T) {
	f := newCoverFixture(t)
	f.events.CoverErr = interfaces.ErrEventNotFound

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	if !errors.Is(err, service.ErrEventNotFound) {
		t.Fatalf("error = %v, want ErrEventNotFound", err)
	}
	if !reflect.DeepEqual(f.blobs.Deleted, []string{f.key}) {
		t.Errorf("deleted %v, want [%s]", f.blobs.Deleted, f.key)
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
			breakIt(f.blobs)

			_, err := f.svc.CompleteCover(context.Background(), f.eventID)

			if !errors.Is(err, failure) || errors.Is(err, service.ErrUploadRejected) {
				t.Fatalf("error = %v, want the storage failure and no rejection", err)
			}
			if len(f.blobs.Deleted) != 0 || len(f.events.CoverWrites) != 0 {
				t.Errorf("deleted %v and wrote %+v, want neither", f.blobs.Deleted, f.events.CoverWrites)
			}
		})
	}
}

func TestListSignsACoverOnlyForEventsWithOne(t *testing.T) {
	f := newCoverFixture(t)
	covered := models.Event{ID: uuid.New(), CoverBucket: "cover-bucket", CoverKey: "events/a/cover.jpg"}
	f.events.Listed = []models.Event{covered, {ID: uuid.New()}}

	events, _, err := f.svc.List(context.Background(), service.Caller{Admin: true}, "", service.Page{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if want := "https://storage.test/download/events/a/cover.jpg"; events[0].CoverURL != want {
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
	if want := "https://storage.test/download/" + f.key; event.CoverURL != want {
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

// A cover that was PUT and never confirmed leaves cover_key empty, and an event
// with no photos has no other reason to reach storage at all.
func TestDeleteEventWithNoPhotosRemovesTheDerivedCoverKey(t *testing.T) {
	f := newCoverFixture(t)

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	if got := f.blobs.DeletedFrom[f.settings.Bucket]; !reflect.DeepEqual(got, []string{f.key}) {
		t.Errorf("deleted from %q: %v, want [%s]", f.settings.Bucket, got, f.key)
	}
}

func TestDeleteEventRemovesTheCoverFromTheBucketItWasStoredIn(t *testing.T) {
	f := newCoverFixture(t).withCover()

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	if got := f.blobs.DeletedFrom["older-bucket"]; !reflect.DeepEqual(got, []string{f.key}) {
		t.Errorf("deleted from older-bucket: %v, want [%s]", got, f.key)
	}
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; len(got) != 0 {
		t.Errorf("deleted from the configured bucket: %v, want nothing", got)
	}
}

func TestDeleteEventBatchesTheCoverWithThePhotos(t *testing.T) {
	f := newCoverFixture(t)
	f.events.Event.CoverBucket = testutil.PhotoBucket
	f.events.Event.CoverKey = f.key
	f.events.Keys = []string{"events/x/a.jpg"}

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	got := f.blobs.DeletedFrom[testutil.PhotoBucket]
	if len(got) != 2 || !slices.Contains(got, f.key) || !slices.Contains(got, "events/x/a.jpg") {
		t.Errorf("deleted %v, want the photo and the cover in one bucket", got)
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

func TestDeleteEventStopsWhenTheEventCannotBeRead(t *testing.T) {
	f := newCoverFixture(t)
	failure := errors.New("connection refused")
	f.events.FindErr = failure

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the read failure", err)
	}
	if len(f.events.DeletedIDs) != 0 || len(f.blobs.Deleted) != 0 {
		t.Errorf("removed rows %v and objects %v after a failed read", f.events.DeletedIDs, f.blobs.Deleted)
	}
}
