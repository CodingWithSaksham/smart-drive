package smoke_test

import (
	"testing"

	"github.com/gofiber/fiber/v3"
)

// TestReadinessIsReachedAgainstTheRealDependencies runs the readiness probe over
// a service wired to a real Postgres, a real Redis and a real key endpoint.
//
// It is the one test that can tell "the service is up" from "the service can
// serve". Everything it checks is opened by app.New: the connection pool, the
// Redis client, and the key set that a request is verified against.
//
// The readiness answer is polled rather than called once, because the key set
// loads in the background — deliberately, so that auth-service starting a moment
// late leaves this service running and rejecting tokens rather than
// crash-looping. A single call would race that goroutine and fail on a healthy
// service. The wait itself lives in waitReady, which the golden tier needs for
// the same reason and before the same key set.
func TestReadinessIsReachedAgainstTheRealDependencies(t *testing.T) {
	s := startStack(t)

	if resp := s.probe(t, "/healthz"); resp.StatusCode != fiber.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", resp.StatusCode)
	}

	body := s.waitReady(t)

	// Each dependency is named in the answer rather than implied by the status,
	// so a probe that reports ready because it checked nothing is distinguishable
	// from one that checked everything.
	for field, want := range map[string]string{
		"database": "connected",
		"redis":    "connected",
		"keys":     "cached",
	} {
		if got := body[field]; got != want {
			t.Errorf("readiness reported %s = %v, want %q", field, got, want)
		}
	}
}
