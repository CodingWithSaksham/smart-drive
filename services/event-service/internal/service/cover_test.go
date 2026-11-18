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
	svc     *service.EventService
	events  *testutil.FakeEvents
	blobs   *testutil.FakeBlobs
	eventID uuid.UUID
	// key is slot A, where an event's first cover goes and where withCover leaves
	// the live cover. replacement is slot B, where the upload replacing it goes.
	key         string
	replacement string
	settings    service.ServiceSettings
}

// newCoverFixture holds one event, with a valid PNG waiting in whichever slot is
// asked about.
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
		key: objectkey.CoverA(eventID), replacement: objectkey.CoverB(eventID), settings: settings,
	}
}

// withCover gives the event a confirmed cover from an earlier upload, in slot A.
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

// servedKey is the object a viewer of the event is sent to right now.
func (f *coverFixture) servedKey(t *testing.T) string {
	t.Helper()

	event, err := f.svc.Get(context.Background(), f.eventID, service.Caller{Admin: true})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	return strings.TrimPrefix(event.CoverURL, "https://storage.test/download/")
}

func TestCoverSlotsAreDerivedFromTheEvent(t *testing.T) {
	id := uuid.New()
	if got, want := objectkey.CoverA(id), "events/"+id.String()+"/cover-a.jpg"; got != want {
		t.Errorf("CoverA() = %q, want %q", got, want)
	}
	if got, want := objectkey.CoverB(id), "events/"+id.String()+"/cover-b.jpg"; got != want {
		t.Errorf("CoverB() = %q, want %q", got, want)
	}
}

func TestRequestCover(t *testing.T) {
	t.Run("signs a PUT to slot A of an event with no cover, in the configured bucket", func(t *testing.T) {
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

	t.Run("signs the slot that is not live", func(t *testing.T) {
		f := newCoverFixture(t)
		for live, want := range map[string]string{f.key: f.replacement, f.replacement: f.key} {
			f.events.Event.CoverBucket, f.events.Event.CoverKey = f.settings.Bucket, live

			upload, err := f.svc.RequestCover(context.Background(), f.eventID, 2048)
			if err != nil {
				t.Fatalf("RequestCover: %v", err)
			}
			if !strings.HasSuffix(upload.URL, "/"+want) {
				t.Errorf("with %q live, url = %q, want it to name %q", live, upload.URL, want)
			}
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

	want := []testutil.CoverWrite{{ID: f.eventID, From: "", Bucket: f.settings.Bucket, Key: f.key}}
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

func TestCompleteCoverSwapsToTheReplacementAndRemovesTheOldSlot(t *testing.T) {
	f := newCoverFixture(t).withCover()
	var statted, read []string
	f.blobs.StatErrOnCall = func(_ int, key string) error {
		statted = append(statted, key)
		return nil
	}
	f.blobs.PrefixOnCall = func(_ int, key string) ([]byte, bool) {
		read = append(read, key)
		return nil, false
	}

	event, err := f.svc.CompleteCover(context.Background(), f.eventID)
	if err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	if want := []string{f.replacement}; !reflect.DeepEqual(statted, want) || !reflect.DeepEqual(read, want) {
		t.Errorf("statted %v and read %v, want only the slot that is not live", statted, read)
	}
	want := []testutil.CoverWrite{{ID: f.eventID, From: f.key, Bucket: f.settings.Bucket, Key: f.replacement}}
	if !reflect.DeepEqual(f.events.CoverWrites, want) {
		t.Errorf("cover writes = %+v, want %+v", f.events.CoverWrites, want)
	}
	if event.CoverURL != "https://storage.test/download/"+f.replacement {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
	// From the bucket the old cover was stored in, which is not the configured one.
	if got := f.blobs.DeletedFrom["older-bucket"]; !reflect.DeepEqual(got, []string{f.key}) {
		t.Errorf("deleted from older-bucket: %v, want [%s]", got, f.key)
	}
	if len(f.blobs.Deleted) != 1 {
		t.Errorf("deleted %v, want only the old slot", f.blobs.Deleted)
	}
}

// The swap is committed by then, so a storage hiccup is not the admin's failure.
func TestCompleteCoverSucceedsWhenTheOldSlotCannotBeDeleted(t *testing.T) {
	f := newCoverFixture(t).withCover()
	f.blobs.DeleteErr = errors.New("storage is unreachable")

	event, err := f.svc.CompleteCover(context.Background(), f.eventID)
	if err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}
	if event.CoverURL != "https://storage.test/download/"+f.replacement {
		t.Errorf("cover_url = %q", event.CoverURL)
	}
}

// Covers confirmed under the old single-key scheme are still replaceable, and the
// object they leave behind is removed.
func TestCompleteCoverReplacesACoverOutsideTheSlots(t *testing.T) {
	f := newCoverFixture(t)
	legacy := "events/" + f.eventID.String() + "/cover.jpg"
	f.events.Event.CoverBucket, f.events.Event.CoverKey = f.settings.Bucket, legacy

	if _, err := f.svc.CompleteCover(context.Background(), f.eventID); err != nil {
		t.Fatalf("CompleteCover: %v", err)
	}

	if f.events.Event.CoverKey != f.key {
		t.Errorf("cover key = %q, want %q", f.events.Event.CoverKey, f.key)
	}
	if !reflect.DeepEqual(f.blobs.Deleted, []string{legacy}) {
		t.Errorf("deleted %v, want [%s]", f.blobs.Deleted, legacy)
	}
}

func TestAReplacementIsNotServedBeforeItIsConfirmed(t *testing.T) {
	f := newCoverFixture(t).withCover()

	upload, err := f.svc.RequestCover(context.Background(), f.eventID, 2048)
	if err != nil {
		t.Fatalf("RequestCover: %v", err)
	}

	if !strings.HasSuffix(upload.URL, "/"+f.replacement) {
		t.Fatalf("the replacement is signed to %q, want %q", upload.URL, f.replacement)
	}
	if got := f.servedKey(t); got != f.key {
		t.Errorf("cover_url names %q while the replacement is unconfirmed, want %q", got, f.key)
	}
}

func TestAnAbandonedReplacementLeavesTheOldCoverServed(t *testing.T) {
	f := newCoverFixture(t).withCover()

	// Asked for twice and never confirmed: the admin gave up, then gave up again.
	for range 2 {
		upload, err := f.svc.RequestCover(context.Background(), f.eventID, 2048)
		if err != nil {
			t.Fatalf("RequestCover: %v", err)
		}
		if !strings.HasSuffix(upload.URL, "/"+f.replacement) {
			t.Errorf("url = %q, want it to name %q", upload.URL, f.replacement)
		}
	}

	if got := f.servedKey(t); got != f.key {
		t.Errorf("cover_url names %q, want the old cover %q", got, f.key)
	}
	if len(f.blobs.Deleted) != 0 || len(f.events.CoverWrites) != 0 {
		t.Errorf("deleted %v and wrote %+v, want neither", f.blobs.Deleted, f.events.CoverWrites)
	}
}

// A completion that read a bad prefix can resume after a valid upload to the same
// slot was confirmed. The verdict it holds is about bytes that are gone.
func TestAStaleRejectionKeepsTheCoverConfirmedMeanwhile(t *testing.T) {
	tests := []struct {
		name        string
		setup       func(*coverFixture)
		wantLive    func(*coverFixture) string
		wantDeleted func(*coverFixture) []string
	}{
		{
			name:        "the event's first cover",
			setup:       func(*coverFixture) {},
			wantLive:    func(f *coverFixture) string { return f.key },
			wantDeleted: func(*coverFixture) []string { return nil },
		},
		{
			name:        "a replacement",
			setup:       func(f *coverFixture) { f.withCover() },
			wantLive:    func(f *coverFixture) string { return f.replacement },
			wantDeleted: func(f *coverFixture) []string { return []string{f.key} },
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := newCoverFixture(t)
			test.setup(f)
			f.blobs.PrefixOnCall = func(call int, _ string) ([]byte, bool) {
				if call != 1 {
					return pngHead, true
				}
				// This completion has read a bad prefix and pauses here, while the
				// admin's valid upload to the same slot is confirmed by another.
				if _, err := f.svc.CompleteCover(context.Background(), f.eventID); err != nil {
					t.Errorf("the other completion: %v", err)
				}
				return zipHead, true
			}

			_, err := f.svc.CompleteCover(context.Background(), f.eventID)

			wantRejection(t, err, "unsupported_format")
			if got, want := f.events.Event.CoverKey, test.wantLive(f); got != want {
				t.Errorf("cover key = %q, want %q", got, want)
			}
			if got, want := f.blobs.Deleted, test.wantDeleted(f); !slices.Equal(got, want) {
				t.Errorf("deleted %v, want %v: the confirmed cover must survive", got, want)
			}
		})
	}
}

func TestTwoValidCompletionsRacingConfirmOneCover(t *testing.T) {
	f := newCoverFixture(t).withCover()
	f.blobs.PrefixOnCall = func(call int, _ string) ([]byte, bool) {
		if call == 1 {
			if _, err := f.svc.CompleteCover(context.Background(), f.eventID); err != nil {
				t.Errorf("the other completion: %v", err)
			}
		}
		return pngHead, true
	}

	event, err := f.svc.CompleteCover(context.Background(), f.eventID)
	if err != nil {
		t.Fatalf("the completion that lost: %v", err)
	}

	if event.CoverURL != "https://storage.test/download/"+f.replacement {
		t.Errorf("cover_url = %q, want the cover as it now stands", event.CoverURL)
	}
	if f.events.Event.CoverKey != f.replacement {
		t.Errorf("cover key = %q, want %q", f.events.Event.CoverKey, f.replacement)
	}
	// The old slot once, by the winner. The loser deletes nothing.
	if !reflect.DeepEqual(f.blobs.Deleted, []string{f.key}) {
		t.Errorf("deleted %v, want [%s]", f.blobs.Deleted, f.key)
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

// A rejected replacement never touched the live cover, so only its own slot goes.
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
			if !reflect.DeepEqual(f.blobs.Deleted, []string{f.replacement}) {
				t.Errorf("deleted %v, want only [%s]", f.blobs.Deleted, f.replacement)
			}
			if f.events.Event.CoverBucket != "older-bucket" || f.events.Event.CoverKey != f.key {
				t.Errorf("cover = (%q, %q), want the old cover left in place", f.events.Event.CoverBucket, f.events.Event.CoverKey)
			}
			if len(f.events.CoverWrites) != 0 {
				t.Errorf("cover writes = %+v, want none", f.events.CoverWrites)
			}
			if got := f.servedKey(t); got != f.key {
				t.Errorf("cover_url names %q, want the old cover %q", got, f.key)
			}
		})
	}
}

// Without the re-read there is no proof the slot is still not live, so the object
// stays for a retry to judge.
func TestARejectionDeletesNothingWhenTheEventCannotBeReRead(t *testing.T) {
	f := newCoverFixture(t).withCover()
	f.blobs.PrefixOnCall = func(int, string) ([]byte, bool) {
		f.events.FindErr = errors.New("connection refused")
		return zipHead, true
	}

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	wantRejection(t, err, "unsupported_format")
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want the object kept", f.blobs.Deleted)
	}
}

// A failed swap decided nothing, so both objects are still needed by a retry.
func TestCompleteCoverDeletesNothingWhenTheSwapFails(t *testing.T) {
	f := newCoverFixture(t).withCover()
	failure := errors.New("connection refused")
	f.events.CoverErr = failure

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the swap failure", err)
	}
	if len(f.blobs.Deleted) != 0 {
		t.Errorf("deleted %v, want nothing", f.blobs.Deleted)
	}
}

func TestCompleteCoverRejectedWhileTheEventIsDeletedStillRemovesTheObject(t *testing.T) {
	f := newCoverFixture(t)
	f.blobs.PrefixOnCall = func(int, string) ([]byte, bool) {
		f.events.Event = nil
		return zipHead, true
	}

	_, err := f.svc.CompleteCover(context.Background(), f.eventID)

	wantRejection(t, err, "unsupported_format")
	if !reflect.DeepEqual(f.blobs.Deleted, []string{f.key}) {
		t.Errorf("deleted %v, want [%s]", f.blobs.Deleted, f.key)
	}
}

func TestCompleteCoverOfAnEventDeletedMeanwhileRemovesTheObject(t *testing.T) {
	f := newCoverFixture(t)
	f.blobs.PrefixOnCall = func(int, string) ([]byte, bool) {
		f.events.Event = nil
		return pngHead, true
	}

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
	covered := models.Event{ID: uuid.New(), CoverBucket: "cover-bucket", CoverKey: "events/a/cover-a.jpg"}
	f.events.Listed = []models.Event{covered, {ID: uuid.New()}}

	events, _, err := f.svc.List(context.Background(), service.Caller{Admin: true}, "", service.Page{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if want := "https://storage.test/download/events/a/cover-a.jpg"; events[0].CoverURL != want {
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

// A cover that was PUT and never confirmed is named by no row and can sit in
// either slot, and an event with no photos has no other reason to reach storage.
func TestDeleteEventWithNoPhotosRemovesBothCoverSlots(t *testing.T) {
	f := newCoverFixture(t)

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	want := []string{f.key, f.replacement}
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; !reflect.DeepEqual(got, want) {
		t.Errorf("deleted from %q: %v, want %v", f.settings.Bucket, got, want)
	}
}

// The live cover is named once, however many reasons there are to delete it.
func TestDeleteEventSendsALiveSlotOnce(t *testing.T) {
	f := newCoverFixture(t)
	f.events.Event.CoverBucket, f.events.Event.CoverKey = f.settings.Bucket, f.key

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	want := []string{f.key, f.replacement}
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; !reflect.DeepEqual(got, want) {
		t.Errorf("deleted from %q: %v, want %v", f.settings.Bucket, got, want)
	}
}

func TestDeleteEventRemovesACoverOutsideTheSlots(t *testing.T) {
	f := newCoverFixture(t)
	legacy := "events/" + f.eventID.String() + "/cover.jpg"
	f.events.Event.CoverBucket, f.events.Event.CoverKey = f.settings.Bucket, legacy

	if err := f.svc.DeleteEvent(context.Background(), f.eventID); err != nil {
		t.Fatalf("DeleteEvent: %v", err)
	}

	want := []string{f.key, f.replacement, legacy}
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; !reflect.DeepEqual(got, want) {
		t.Errorf("deleted from %q: %v, want %v", f.settings.Bucket, got, want)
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
	// Uploads land in the configured bucket, so an unconfirmed one can be there.
	want := []string{f.key, f.replacement}
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; !reflect.DeepEqual(got, want) {
		t.Errorf("deleted from the configured bucket: %v, want %v", got, want)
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
	if got := f.blobs.DeletedFrom[f.settings.Bucket]; !reflect.DeepEqual(got, []string{f.key, f.replacement}) {
		t.Errorf("deleted from the configured bucket: %v, want both slots", got)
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
