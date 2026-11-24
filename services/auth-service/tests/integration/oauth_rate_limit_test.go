package integration_test

// One client, one request, one decrement. The limiter's counter is a single key
// per address (`rate_limit:<ip>`), and every route group it is mounted on writes
// that same key — so a chain that runs twice for one request counts it twice,
// and the ten-a-minute ceiling the README documents is five on whichever routes
// the second chain covers.
//
// The nested group is the shape that makes this possible: Fiber's `Use` on a
// path is a prefix match, so a limiter on /v1 already runs for /v1/oauth/*, and
// mounting a second one on the nested group adds a second pass over the same
// request rather than a second guard. Nothing here is about the limiter itself;
// it is about how many times the app asks it.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// TestTheLimiterCountsAnOAuthRequestOnce drives one request at each of the three
// OAuth routes through the app a deployment serves and reads the counter the
// limiter keeps.
//
// The counter is the assertion, not the status: a route that was limited twice
// still answers, still carries both rate-limit headers, and still refuses on the
// same key — it simply refuses after five requests instead of ten. Reading
// `rate_limit:<peer>` after one request is the difference the client cannot see.
//
// X-RateLimit-Remaining is asserted with it because it is the client-visible
// half of the same number: the second pass overwrites the first's "9" with "8",
// so a client half-way through its window is told it has less than it does — and
// the next /v1/refresh on the same address can then be refused early.
func TestTheLimiterCountsAnOAuthRequestOnce(t *testing.T) {
	env := newTestEnv(t)

	// The limiter keys on the address a request resolves to. Nothing here sets
	// TRUSTED_PROXIES, so that is app.Test's own placeholder peer for every
	// request in this suite — the same key the rest of the file clears.
	counterKey := "rate_limit:" + testPeerAddress
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"the start of the flow", http.MethodGet, "/v1/oauth/google", ""},
		{"the callback", http.MethodGet, "/v1/oauth/google/callback?code=stolen&state=guessed", ""},
		{"the exchange", http.MethodPost, "/v1/oauth/exchange", `{"code":"never-issued"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fresh window per case. The counter is one key shared by every
			// route, so a count left from the case above would read as a second
			// decrement here.
			if err := env.redis.Del(ctx, counterKey).Err(); err != nil {
				t.Fatalf("clear the counter: %v", err)
			}

			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)

			resp, err := env.app.Test(req, fiber.TestConfig{Timeout: requestTimeout})
			if err != nil {
				t.Fatalf("%s %s: %v", tc.method, tc.path, err)
			}
			defer resp.Body.Close()

			count, err := env.redis.Get(ctx, counterKey).Int64()
			if err != nil {
				t.Fatalf("read the counter: %v", err)
			}
			if count != 1 {
				t.Errorf("%s %s counted %d requests against the client, want 1",
					tc.method, tc.path, count)
			}

			if remaining := resp.Header.Get("X-RateLimit-Remaining"); remaining != "9" {
				t.Errorf("%s %s: X-RateLimit-Remaining = %q, want \"9\" — ten a minute leaves nine after the first",
					tc.method, tc.path, remaining)
			}
		})
	}
}
