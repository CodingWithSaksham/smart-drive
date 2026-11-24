package testutil_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

func TestFakeEventsDeleteAnswersNotFoundForAnUnknownEvent(t *testing.T) {
	fake := &testutil.FakeEvents{}

	if _, err := fake.Delete(context.Background(), uuid.New(), time.Hour); !errors.Is(err, interfaces.ErrEventNotFound) {
		t.Fatalf("err = %v, want ErrEventNotFound", err)
	}
}

func TestFakeEventsDeleteForgetsTheEventAndKeepsItsCoverRows(t *testing.T) {
	ctx := context.Background()
	for name, seed := range map[string]func(*testutil.FakeEvents, models.Event){
		"held in the map":   func(f *testutil.FakeEvents, e models.Event) { f.Events = map[uuid.UUID]models.Event{e.ID: e} },
		"held as the event": func(f *testutil.FakeEvents, e models.Event) { f.Event = &e },
	} {
		t.Run(name, func(t *testing.T) {
			event := models.Event{ID: uuid.New(), CoverBucket: "bucket", CoverKey: "cover"}
			fake := &testutil.FakeEvents{}
			seed(fake, event)
			pending := models.CoverObject{ID: uuid.New(), EventID: event.ID}
			fake.PutCoverObject(pending)

			cover, err := fake.Delete(ctx, event.ID, time.Hour)
			if err != nil {
				t.Fatalf("Delete: %v", err)
			}
			if cover.Bucket != "bucket" || cover.Key != "cover" {
				t.Errorf("cover = %+v", cover)
			}
			if _, err := fake.FindByID(ctx, event.ID, nil); !errors.Is(err, interfaces.ErrEventNotFound) {
				t.Errorf("FindByID after Delete: err = %v, want ErrEventNotFound", err)
			}
			if _, held := fake.CoverObjects[pending.ID]; !held {
				t.Error("the pending upload's row went with the event")
			}
		})
	}
}

func TestFakeEventsDeleteErrorChangesNothing(t *testing.T) {
	event := models.Event{ID: uuid.New()}
	failure := errors.New("delete failed")
	fake := &testutil.FakeEvents{Event: &event, DeleteErr: failure}

	if _, err := fake.Delete(context.Background(), event.ID, time.Hour); !errors.Is(err, failure) {
		t.Fatalf("err = %v, want the configured failure", err)
	}
	if _, err := fake.FindByID(context.Background(), event.ID, nil); err != nil {
		t.Errorf("FindByID after a failed Delete: %v", err)
	}
}
