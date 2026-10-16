package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"

	"github.com/gofiber/fiber/v3"
)

// TestEveryRequestCarriesADeadline pins the middleware that makes the request
// context usable at all.
//
// Fiber v3's Ctx.Context() returns a plain context.Background() unless something
// installs one, so without this the repositories and the object store both run
// unbounded: a dependency that accepts a connection and then stalls pins the
// handler goroutine and its database connection, and with the pool capped the
// service stops answering anything.
func TestEveryRequestCarriesADeadline(t *testing.T) {
	app := fiber.New()
	app.Use(middleware.RequestTimeout())
	app.Get("/", func(c fiber.Ctx) error {
		deadline, ok := c.Context().Deadline()
		if !ok {
			return c.Status(fiber.StatusInternalServerError).SendString("no deadline")
		}
		if time.Until(deadline) <= 0 {
			return c.Status(fiber.StatusInternalServerError).SendString("deadline already passed")
		}
		return c.SendStatus(fiber.StatusOK)
	})

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200 — the handler saw no usable deadline", resp.StatusCode)
	}
}
