package app_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/queue"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

// consumer builds the consumer's handler over a service wired to the fakes, so
// that which applier an arm reached is observable as the write it made.
//
// The handler is built by the code the binary runs — the same function `New`
// hands to the consumer — rather than by a copy of the switch, which is the
// point: what an arm routes to is a decision nothing else in this suite can
// reach, and a test that restated the decision would go on passing while the
// real arm was wired to the wrong applier.
func consumer(t *testing.T) (queue.ResultHandler, *testutil.FakePhotos, *testutil.FakeFaces, *testutil.FakeResults) {
	t.Helper()

	photos, faces, results := &testutil.FakePhotos{}, &testutil.FakeFaces{}, &testutil.FakeResults{}
	eventService, err := service.NewEventService(
		&testutil.FakeEvents{}, photos, faces, results, &testutil.FakeBlobs{}, &testutil.FakeJobs{},
		testutil.EventsSettings(),
	)
	if err != nil {
		t.Fatalf("build the service over fakes: %v", err)
	}

	return app.ResultsHandler(eventService), photos, faces, results
}

// finishedPhoto is one photo the pipeline has already dealt with.
func finishedPhoto() *models.Photo {
	return &models.Photo{ID: uuid.New(), EventID: uuid.New(), Status: models.PhotoStatusCompleted}
}

// presenceFor is the message a scan publishes: one user, one photo, one
// distance, and no job for either of them to answer.
func presenceFor(photo *models.Photo) contract.Presence {
	return contract.Presence{
		SchemaVersion: contract.SchemaVersion,
		MessageType:   contract.MessageTypePresence,
		EventID:       photo.EventID,
		PhotoID:       photo.ID,
		UserID:        uuid.New(),
		Distance:      0.24,
		MatchedAt:     time.Now().Unix(),
	}
}

// TestAConsumedMessageReachesTheApplierForItsType is the routing decision the
// handler is, and nothing else in the suite covers it.
//
// The queue hands the handler whichever of the results queue's two types a body
// declared, and the handler is what turns that into a call. The queue's own
// tests drive a double of this function and the service's tests call its two
// methods directly, so an arm wired to the wrong applier — a presence applied
// through the ledger and the lifecycle, a result added as a single match —
// would leave the suite green while the service stored the wrong thing.
func TestAConsumedMessageReachesTheApplierForItsType(t *testing.T) {
	t.Run("a presence is applied additively", func(t *testing.T) {
		handle, photos, faces, results := consumer(t)
		photo := finishedPhoto()
		photos.Photo = photo
		presence := presenceFor(photo)

		if err := handle(context.Background(), contract.Message{Presence: &presence}, queue.Delivery{}); err != nil {
			t.Fatalf("the handler refused a presence: %v", err)
		}

		// The additive write is the presence's whole meaning: one row added to a
		// photo, without the delete that a replace brings with it.
		if faces.AddCalls != 1 || len(faces.Added) != 1 {
			t.Fatalf("AddMatch called %d times (%d stored), want the presence applied additively",
				faces.AddCalls, len(faces.Added))
		}
		if faces.Added[0].UserID != presence.UserID || faces.Added[0].Distance != presence.Distance {
			t.Errorf("stored %+v, want the user and distance the presence carried (%s, %v)",
				faces.Added[0], presence.UserID, presence.Distance)
		}
		if faces.ReplaceCalls != 0 {
			t.Error("a presence replaced the photo's matches")
		}
		// And it claimed no ledger entry, because it answers no job and the key it
		// would be recorded under is a result's.
		if len(results.Recorded) != 0 {
			t.Errorf("the ledger recorded %v for a presence", results.Recorded)
		}
	})

	t.Run("a result is applied against its job", func(t *testing.T) {
		handle, photos, faces, results := consumer(t)
		photo := finishedPhoto()
		photo.JobKey = contract.JobKey(photo.EventID, photo.ID)
		photos.Photo = photo

		result := contract.Result{
			SchemaVersion: contract.SchemaVersion,
			MessageType:   contract.MessageTypeResult,
			JobKey:        photo.JobKey,
			EventID:       photo.EventID,
			PhotoID:       photo.ID,
			Status:        contract.StatusCompleted,
			Matches:       []contract.Match{{UserID: uuid.New(), Distance: 0.18}},
			ProcessedAt:   time.Now().Unix(),
		}

		if err := handle(context.Background(), contract.Message{Result: &result}, queue.Delivery{}); err != nil {
			t.Fatalf("the handler refused a result: %v", err)
		}

		if faces.ReplaceCalls != 1 || faces.AddCalls != 0 {
			t.Errorf("ReplaceMatches called %d times and AddMatch %d times, want the result applied by replacement",
				faces.ReplaceCalls, faces.AddCalls)
		}
		if len(results.Recorded) != 1 {
			t.Errorf("the ledger recorded %v, want the job key once", results.Recorded)
		}
	})
}

// TestAPresenceThatCouldNotBeStoredIsNotAPermanentRefusal pins the polarity of
// the failure the presence arm reports, which is the one property here that
// losing would be silent.
//
// A permanent refusal is acknowledged, and acknowledging deletes the message — so
// an arm that answered a presence's failure permanently would delete every
// presence the moment its store hiccuped, and the matches would be gone with no
// error anywhere and nothing left to redeliver. The arm's comment says so; this
// is the test that makes the comment true, and the reason the handler is a named
// function a test can reach at all.
func TestAPresenceThatCouldNotBeStoredIsNotAPermanentRefusal(t *testing.T) {
	handle, photos, faces, _ := consumer(t)
	photo := finishedPhoto()
	photos.Photo = photo
	presence := presenceFor(photo)

	faces.AddErr = errors.New("connection refused")

	err := handle(context.Background(), contract.Message{Presence: &presence}, queue.Delivery{})
	if err == nil {
		t.Fatal("the handler reported success for a presence it could not store, so the queue would acknowledge it")
	}

	var refusal *contract.Error
	if errors.As(err, &refusal) && refusal.Permanent {
		t.Fatalf("error %v is marked permanent, so the queue would delete a presence whose match this service could still store", err)
	}
}
