package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"

	"github.com/gofiber/fiber/v3"
)

// keyCounter stands in for the key store: how many keys are cached is the one
// dependency readiness reports that is not a ping, and it has no business
// reaching auth-service in a test.
type keyCounter struct{ cached int }

func (k keyCounter) KeysCached(context.Context) (int, error) { return k.cached, nil }

// TestReadinessChecksTheRealDependencies runs the probes the handler tests
// replace with fakes.
//
// `PostgresProbe` and `RedisProbe` are the code that actually talks to a
// database and a Redis — opening the pool, bounding the ping, reading the error.
// The unit tests beside the handler pass closures instead, so neither was ever
// executed; this is the pair a deployment depends on to decide whether this
// instance can serve.
func TestReadinessChecksTheRealDependencies(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	redisURL := os.Getenv("REDIS_URL")
	if dsn == "" || redisURL == "" {
		t.Skip("DATABASE_URL and REDIS_URL are needed — this runs under the compose test profile")
	}

	db, err := database.NewPostgresDB(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	client, err := database.NewRedisClient(context.Background(), redisURL)
	if err != nil {
		t.Fatalf("open redis: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	app := fiber.New()
	handler := handlers.NewHealthHandler("event-service", handlers.HealthProbes{
		Database: handlers.PostgresProbe(db),
		Redis:    handlers.RedisProbe(client),
		Keys:     keyCounter{cached: 1},
	})
	app.Get("/healthz", handler.Live)
	app.Get("/health", handler.Check)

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

	t.Run("liveness answers without touching anything", func(t *testing.T) {
		status, body := call(t, "/healthz")
		if status != fiber.StatusOK || body["status"] != "alive" {
			t.Errorf("status=%d body=%v, want 200 alive", status, body)
		}
	})

	t.Run("readiness reports the real dependencies as connected", func(t *testing.T) {
		status, body := call(t, "/health")

		if status != fiber.StatusOK {
			t.Fatalf("status = %d, want 200 (body %v)", status, body)
		}
		for key, want := range map[string]any{
			"status": "healthy", "service": "event-service",
			"database": "connected", "redis": "connected", "keys": "cached",
		} {
			if body[key] != want {
				t.Errorf("%s = %v, want %v", key, body[key], want)
			}
		}
	})

	t.Run("a closed pool is reported rather than hung", func(t *testing.T) {
		// The ping is bounded, so a pool that cannot answer gives up rather than
		// holding the probe until the orchestrator kills it and reports nothing.
		closed, err := db.DB()
		if err != nil {
			t.Fatalf("get the pool: %v", err)
		}
		if err := closed.Close(); err != nil {
			t.Fatalf("close the pool: %v", err)
		}

		status, body := call(t, "/health")
		if status != fiber.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503 (body %v)", status, body)
		}
		if body["database"] != "disconnected" {
			t.Errorf("database = %v, want disconnected", body["database"])
		}
	})
}

// TestRedisProbeFailsOnAClosedClient is the other half of the same pair: the
// probe has to report a store it cannot reach, not merely a healthy one.
func TestRedisProbeFailsOnAClosedClient(t *testing.T) {
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		t.Skip("REDIS_URL is needed — this runs under the compose test profile")
	}

	client, err := database.NewRedisClient(context.Background(), redisURL)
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
