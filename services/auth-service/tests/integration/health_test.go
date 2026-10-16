package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"

	"github.com/gofiber/fiber/v3"
)

// TestReadinessChecksTheRealDependencies runs the probes the unit tests replace
// with closures.
//
// PostgresProbe and RedisProbe are the code that actually talks to a database and
// a Redis — opening the pool, bounding the ping, reading the error — and the
// unit tests beside the handler pass stand-ins instead, so neither is executed
// there. This is the pair a deployment depends on to decide whether this
// instance can serve, held against the compose stack's real Postgres and Redis.
func TestReadinessChecksTheRealDependencies(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	redisURL := os.Getenv("REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("DATABASE_URL and REDIS_URL are needed — this runs under the compose test profile")
	}

	db, err := database.NewPostgresDB(dsn)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	client, err := database.NewRedisClient(redisURL)
	if err != nil {
		t.Fatalf("open redis: %v", err)
	}

	app := fiber.New()
	handler := handlers.NewHealthHandler("auth-service", handlers.HealthProbes{
		Database: handlers.PostgresProbe(db),
		Redis:    handlers.RedisProbe(client),
	})
	app.Get("/healthz", handler.Live)
	app.Get("/ready", handler.Check)
	app.Get("/health", handler.Check)

	// call returns the status and the decoded body, which is asserted whole
	// rather than key by key: the body is a constant, and a real driver error is
	// the text most likely to make it stop being one.
	call := func(t *testing.T, path string) (int, map[string]any) {
		t.Helper()

		resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })

		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return resp.StatusCode, body
	}

	// One verdict per path, asserted as the exact map it is.
	expect := func(t *testing.T, path string, wantStatus int, want string) {
		t.Helper()

		status, body := call(t, path)
		if status != wantStatus {
			t.Errorf("%s: status = %d, want %d (body %v)", path, status, wantStatus, body)
		}
		if wantBody := map[string]any{"status": want}; !reflect.DeepEqual(body, wantBody) {
			t.Errorf("%s: body = %v, want %v", path, body, wantBody)
		}
	}

	t.Run("liveness answers without touching anything", func(t *testing.T) {
		expect(t, "/healthz", http.StatusOK, "ok")
	})

	t.Run("both dependencies answer", func(t *testing.T) {
		expect(t, "/ready", http.StatusOK, "ok")
	})

	// The two below close a live connection rather than describing one: what the
	// probe has to do with a store it can no longer reach is report it, within
	// pingTimeout, instead of holding the request until the orchestrator kills it
	// and reports nothing.
	t.Run("a closed redis is reported rather than hung", func(t *testing.T) {
		if err := client.Close(); err != nil {
			t.Fatalf("close redis: %v", err)
		}

		expect(t, "/ready", http.StatusServiceUnavailable, "unavailable")
	})

	t.Run("a closed pool is reported rather than hung", func(t *testing.T) {
		sqlDB, err := db.DB()
		if err != nil {
			t.Fatalf("get the pool: %v", err)
		}
		if err := sqlDB.Close(); err != nil {
			t.Fatalf("close the pool: %v", err)
		}

		expect(t, "/ready", http.StatusServiceUnavailable, "unavailable")
		// The alias is held to the same verdict on the same broken stack.
		expect(t, "/health", http.StatusServiceUnavailable, "unavailable")
	})
}

// TestRedisProbeFailsOnAClosedClient is the other half of the same pair: the
// probe has to report a store it cannot reach, not merely a healthy one. It is
// separate because the test above reaches Redis only while it is up.
func TestRedisProbeFailsOnAClosedClient(t *testing.T) {
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		t.Skip("REDIS_URL is needed — this runs under the compose test profile")
	}

	client, err := database.NewRedisClient(redisURL)
	if err != nil {
		t.Fatalf("open redis: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("close redis: %v", err)
	}

	if err := handlers.RedisProbe(client)(context.Background()); err == nil {
		t.Error("the probe reported a closed client as reachable")
	}
}
