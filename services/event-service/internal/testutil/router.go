package testutil

import (
	"context"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/gofiber/fiber/v3"
)

// RouterDeps builds the route table's dependencies over fakes.
//
// It is what lets a test construct the real router — the real middleware chain,
// in the real order, over the real route table — with nothing behind it. A test
// that rebuilt the chain itself would be asserting against its own copy, which
// passes while the service drifts.
func RouterDeps(t *testing.T) app.RouterDeps {
	t.Helper()

	events, err := service.NewEventService(
		&FakeEvents{}, &FakePhotos{}, &FakeFaces{}, &FakeResults{}, &FakeBlobs{}, &FakeJobs{},
		EventsSettings(),
	)
	if err != nil {
		t.Fatalf("build the service over fakes: %v", err)
	}

	healthy := func(context.Context) error { return nil }
	return app.RouterDeps{
		Events: handlers.NewEventHandler(events),
		Health: handlers.NewHealthHandler("event-service", handlers.HealthProbes{
			Database: healthy,
			Redis:    healthy,
			Keys:     FakeKeyCounter{Cached: 1},
		}),
		Keys: &FakeKeyStore{},
	}
}

// Router is the real router over fakes: the real middleware chain, in the order
// NewRouter registers it, over the real route table.
//
// It is what lets a test assert what the service is rather than what a copy of
// it does. The chain and the table are both built by the code the binary runs,
// so a route registered on the app instead of on the /v1 group, or a middleware
// registered on the wrong side of another, fails here — while a chain a test
// assembled itself would answer the same way with the service's own chain
// missing a link.
func Router(t *testing.T) *fiber.App {
	t.Helper()

	return app.NewRouter(&config.Config{FrontendURL: "http://localhost:5173"}, RouterDeps(t))
}
