package unit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/middleware"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

// TestRateLimiterServesTrafficWhenTheCounterStoreIsUnreachable pins the
// direction the limiter fails in. The counter lives in Redis, so a Redis outage
// takes the counter with it; the middleware is written to let the request
// through rather than to reject it, and that choice is a deliberate one — it
// keeps logins working during an outage at the cost of the ceiling not
// applying for its duration.
//
// It is asserted rather than left to the comment because it is the sort of
// behaviour a later reader "fixes": rejecting on a store error looks safer, and
// would turn a Redis blip into a total outage of every route the limiter is
// mounted on.
func TestRateLimiterServesTrafficWhenTheCounterStoreIsUnreachable(t *testing.T) {
	t.Parallel()

	// Nothing listens on this port, so every Incr fails.
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: 0})
	t.Cleanup(func() { _ = client.Close() })

	served := 0
	app := fiber.New()
	app.Use(middleware.NewRateLimiter(client).AuthLimit())
	app.Get("/limited", func(c fiber.Ctx) error {
		served++
		return c.SendStatus(fiber.StatusOK)
	})

	// More than the limit, so a limiter that counted anything at all — or that
	// rejected on the store error — would stop answering 200 part-way through.
	for i := range 3 {
		req := httptest.NewRequest(http.MethodGet, "/limited", nil)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status %d, want the handler's 200 — the limiter must not reject on a store error",
				i, resp.StatusCode)
		}
	}

	if served != 3 {
		t.Errorf("handler ran %d times, want 3", served)
	}
}
