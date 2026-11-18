package service_test

import (
	"context"
	"errors"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

// newVisibilityService builds the service over fakes a caller can inspect.
func newVisibilityService(t *testing.T, events *testutil.FakeEvents, photos *testutil.FakePhotos) *service.EventService {
	t.Helper()

	svc, err := service.NewEventService(
		events, photos, &testutil.FakeFaces{}, &testutil.FakeResults{}, &testutil.FakeBlobs{}, &testutil.FakeJobs{},
		testutil.EventsSettings(),
	)
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	return svc
}

// wantFilter asserts the user a read narrowed to; nil is the caller who is shown
// everything.
func wantFilter(t *testing.T, read string, got, want *uuid.UUID) {
	t.Helper()

	switch {
	case want == nil && got != nil:
		t.Errorf("%s was narrowed to %s, want no filter at all", read, *got)
	case want != nil && got == nil:
		t.Errorf("%s carried no filter, want %s", read, *want)
	case want != nil && *got != *want:
		t.Errorf("%s narrowed to %s, want %s", read, *got, *want)
	}
}

// TestReadsAreScopedByRole holds the decision the two roles turn on: an ordinary
// user's reads are narrowed to themselves, and an administrator's are not
// narrowed at all.
//
// What is asserted is the filter that reaches the repository rather than the
// rows that come back, and that is the honest half to check here: these fakes
// hold one row and no face rows, so they cannot filter by anything. The query
// that honours the filter — an EXISTS over photo_faces — is proven against
// Postgres in the integration tier, which is the only tier that can prove it.
func TestReadsAreScopedByRole(t *testing.T) {
	eventID := uuid.New()
	event := &models.Event{ID: eventID, OwnerID: uuid.New(), Name: "Convocation"}

	ordinaryID := uuid.New()
	adminID := uuid.New()

	ordinary := service.Caller{ID: ordinaryID}
	admin := service.Caller{ID: adminID, Admin: true}

	ctx := context.Background()

	t.Run("an ordinary user's listing is narrowed to them", func(t *testing.T) {
		events := &testutil.FakeEvents{}
		svc := newVisibilityService(t, events, &testutil.FakePhotos{})

		if _, _, err := svc.List(ctx, ordinary, "", service.Page{}); err != nil {
			t.Fatalf("List: %v", err)
		}
		wantFilter(t, "List", events.LastListVisibleTo, &ordinaryID)
	})

	t.Run("an administrator's listing is not narrowed", func(t *testing.T) {
		events := &testutil.FakeEvents{}
		svc := newVisibilityService(t, events, &testutil.FakePhotos{})

		if _, _, err := svc.List(ctx, admin, "", service.Page{}); err != nil {
			t.Fatalf("List: %v", err)
		}
		wantFilter(t, "List", events.LastListVisibleTo, nil)
	})

	t.Run("the total is narrowed with the page", func(t *testing.T) {
		events := &testutil.FakeEvents{}
		svc := newVisibilityService(t, events, &testutil.FakePhotos{})

		if _, _, err := svc.List(ctx, ordinary, "", service.Page{}); err != nil {
			t.Fatalf("List: %v", err)
		}
		// A total over the whole catalogue beside a page of one leaves the
		// client paging for rows the query will never return, so the two reads
		// have to be handed the same filter.
		wantFilter(t, "Count", events.LastCountVisibleTo, &ordinaryID)
	})

	t.Run("an ordinary user reading one event is scoped by it", func(t *testing.T) {
		events := &testutil.FakeEvents{Event: event}
		svc := newVisibilityService(t, events, &testutil.FakePhotos{})

		if _, err := svc.Get(ctx, eventID, ordinary); err != nil {
			t.Fatalf("Get: %v", err)
		}
		wantFilter(t, "Get", events.LastFindVisibleTo, &ordinaryID)
	})

	t.Run("an administrator reads one event unscoped", func(t *testing.T) {
		events := &testutil.FakeEvents{Event: event}
		svc := newVisibilityService(t, events, &testutil.FakePhotos{})

		if _, err := svc.Get(ctx, eventID, admin); err != nil {
			t.Fatalf("Get: %v", err)
		}
		wantFilter(t, "Get", events.LastFindVisibleTo, nil)
	})

	t.Run("an ordinary user's photo listing is narrowed whatever they ask for", func(t *testing.T) {
		events := &testutil.FakeEvents{Event: event}
		photos := &testutil.FakePhotos{}
		svc := newVisibilityService(t, events, photos)

		// mine=false is the request that used to widen: the query parameter is
		// client-supplied and defaults false, so a user who simply omits it was
		// shown every photo in the event. What they ask for must not decide this.
		if _, _, err := svc.ListPhotos(ctx, eventID, ordinary, false, service.Page{}); err != nil {
			t.Fatalf("ListPhotos: %v", err)
		}
		wantFilter(t, "ListPhotos", photos.UserFilter, &ordinaryID)
		// And the event it lists is scoped by the same caller. That lookup is a
		// second place the rule is applied to this route, and it is the one that
		// decides whether the route answers a list at all: unfiltered, an event
		// this user does not appear in stops being a 404 and becomes a 200 that
		// confirms the id is real and the event empty.
		wantFilter(t, "ListPhotos event", events.LastFindVisibleTo, &ordinaryID)
	})

	t.Run("an administrator's photo listing is unscoped", func(t *testing.T) {
		photos := &testutil.FakePhotos{}
		svc := newVisibilityService(t, &testutil.FakeEvents{Event: event}, photos)

		if _, _, err := svc.ListPhotos(ctx, eventID, admin, false, service.Page{}); err != nil {
			t.Fatalf("ListPhotos: %v", err)
		}
		wantFilter(t, "ListPhotos", photos.UserFilter, nil)
	})

	t.Run("an administrator may still narrow to their own photos", func(t *testing.T) {
		photos := &testutil.FakePhotos{}
		svc := newVisibilityService(t, &testutil.FakeEvents{Event: event}, photos)

		if _, _, err := svc.ListPhotos(ctx, eventID, admin, true, service.Page{}); err != nil {
			t.Fatalf("ListPhotos: %v", err)
		}
		// The administrator's own id, not the filter they declined: mine is a
		// narrowing they may ask for, and it is the only sense in which the
		// parameter still does anything.
		wantFilter(t, "ListPhotos", photos.UserFilter, &adminID)
	})
}

// TestUploadsForAMissingEventIsANotFound covers the check that took the place of
// the ownership lookup on that path.
//
// Nothing else there proves the event exists: the photos are inserted against
// its id, so without this the request reaches the database with an event_id that
// names no row. What that costs is worth stating, because it is the difference
// between two kinds of wrong. photos.event_id carries a foreign key
// (models/photo.go:89), so the insert is refused and the caller gets a 500 for
// what is really a 404 — loud, and wrong only about the status.
//
// A table without that constraint would instead have stored the rows, and an
// orphaned photo is not a wrong status code. It is data nothing names: the
// event's own delete never cascades to it, its objects are never cleaned up, and
// no later reader can tell it from a photo whose event was deleted. The
// constraint is what made this a bug rather than a mess, and this check is what
// makes it neither — so if the constraint is ever dropped, the thing to keep is
// the check, not the silence.
func TestUploadsForAMissingEventIsANotFound(t *testing.T) {
	// No Event on the fake, so the repository answers "not there".
	svc := newVisibilityService(t, &testutil.FakeEvents{}, &testutil.FakePhotos{})

	_, err := svc.RequestUploads(context.Background(), uuid.New(), []service.UploadRequest{{SizeBytes: 1024, SHA256: hashOf("a")}})
	if !errors.Is(err, service.ErrEventNotFound) {
		t.Errorf("err = %v, want ErrEventNotFound", err)
	}
}

// TestUploadsAskWhetherTheEventExistsRatherThanReadingIt pins which question the
// upload path asks.
//
// Both answers would be right, and only one is cheap. Reading an event computes
// its photo_count in the same statement — a count over every photo it holds —
// and this path throws all of that away to learn that the row is there, on the
// request that runs once per upload batch. An event of fifty thousand photos
// would aggregate all of them before signing a single URL.
func TestUploadsAskWhetherTheEventExistsRatherThanReadingIt(t *testing.T) {
	eventID := uuid.New()
	events := &testutil.FakeEvents{Event: &models.Event{ID: eventID, Name: "Convocation"}}
	svc := newVisibilityService(t, events, &testutil.FakePhotos{})

	if _, err := svc.RequestUploads(context.Background(), eventID, []service.UploadRequest{{SizeBytes: 1024, SHA256: hashOf("a")}}); err != nil {
		t.Fatalf("RequestUploads: %v", err)
	}
	if events.ExistsCalls == 0 {
		t.Error("the upload path read the whole event instead of asking whether it exists")
	}
	// Which id it asked about matters as much as that it asked. This case used
	// to pass a fresh id and still succeed, because the fake answered "I hold
	// an event" rather than comparing — and against the real query that id
	// would have come back false, turning a signed batch into a refusal.
	if events.LastExistsID != eventID {
		t.Errorf("the upload path asked about event %s, want %s", events.LastExistsID, eventID)
	}

	// The refusal the comparison exists for. An id naming no event reaches the
	// database as a foreign-key violation otherwise, which comes back a 500 for
	// what is really a 404.
	_, err := svc.RequestUploads(context.Background(), uuid.New(), []service.UploadRequest{{SizeBytes: 1024, SHA256: hashOf("a")}})
	if !errors.Is(err, service.ErrEventNotFound) {
		t.Errorf("an upload batch for an event that is not there = %v, want %v", err, service.ErrEventNotFound)
	}
}
