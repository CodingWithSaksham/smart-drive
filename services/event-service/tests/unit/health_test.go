package unit_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"

	"github.com/gofiber/fiber/v3"
)

// fakeKeyCounter stands in for the JWKS store, which is the one dependency whose
// state is not a plain ping.
type fakeKeyCounter struct {
	cached int
	err    error
}

func (f *fakeKeyCounter) KeysCached(_ context.Context) (int, error) { return f.cached, f.err }

func healthApp(probes handlers.HealthProbes) *fiber.App {
	app := fiber.New()
	handler := handlers.NewHealthHandler("event-service", probes)
	app.Get("/healthz", handler.Live)
	app.Get("/health", handler.Check)
	return app
}

func healthyProbes() handlers.HealthProbes {
	return handlers.HealthProbes{
		Database: func(context.Context) error { return nil },
		Redis:    func(context.Context) error { return nil },
		Keys:     &fakeKeyCounter{cached: 1},
	}
}

func callHealth(t *testing.T, app *fiber.App, path string) (int, map[string]any) {
	t.Helper()

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("health body is not JSON: %v", err)
	}
	return resp.StatusCode, body
}

func TestHealthLive(t *testing.T) {
	tests := []struct {
		name   string
		probes handlers.HealthProbes
	}{
		{"all healthy", healthyProbes()},
		{
			// Liveness must not fail because a dependency is briefly down.
			// Restarting every replica turns one dependency's bad minute into an
			// outage of this service.
			name: "every dependency down",
			probes: handlers.HealthProbes{
				Database: func(context.Context) error { return errors.New("dial tcp: connection refused") },
				Redis:    func(context.Context) error { return errors.New("dial tcp: connection refused") },
				Keys:     &fakeKeyCounter{err: errors.New("dial tcp: connection refused")},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, body := callHealth(t, healthApp(test.probes), "/healthz")

			if status != http.StatusOK {
				t.Fatalf("status = %d, want 200", status)
			}
			if body["status"] != "alive" {
				t.Errorf("status = %v, want alive", body["status"])
			}
		})
	}
}

func TestHealthCheckReportsEveryDependency(t *testing.T) {
	status, body := callHealth(t, healthApp(healthyProbes()), "/health")

	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	want := map[string]any{
		"status":   "healthy",
		"service":  "event-service",
		"database": "connected",
		"redis":    "connected",
		"keys":     "cached",
	}
	for key, value := range want {
		if body[key] != value {
			t.Errorf("%s = %v, want %v", key, body[key], value)
		}
	}
	if _, ok := body["timestamp"]; !ok {
		t.Error("no timestamp in the readiness body")
	}
}

func TestHealthCheckFailsClosed(t *testing.T) {
	// Each case leaves exactly one dependency broken, so the response has to say
	// which — a 503 with every field "connected" tells an operator nothing.
	tests := []struct {
		name      string
		probes    handlers.HealthProbes
		wantField string
		wantValue string
	}{
		{
			name: "database unreachable",
			probes: handlers.HealthProbes{
				Database: func(context.Context) error { return errors.New("dial tcp 10.0.0.5:5432: connection refused") },
				Redis:    func(context.Context) error { return nil },
				Keys:     &fakeKeyCounter{cached: 1},
			},
			wantField: "database",
			wantValue: "disconnected",
		},
		{
			name: "redis unreachable",
			probes: handlers.HealthProbes{
				Database: func(context.Context) error { return nil },
				Redis:    func(context.Context) error { return errors.New("dial tcp 10.0.0.6:6379: connection refused") },
				Keys:     &fakeKeyCounter{cached: 1},
			},
			wantField: "redis",
			wantValue: "disconnected",
		},
		{
			name: "key store unreadable",
			probes: handlers.HealthProbes{
				Database: func(context.Context) error { return nil },
				Redis:    func(context.Context) error { return nil },
				Keys:     &fakeKeyCounter{err: errors.New("read cached JWKS: connection refused")},
			},
			wantField: "keys",
			wantValue: "unreadable",
		},
		{
			// The case a Redis ping cannot see: Redis is fine and holds nothing,
			// so this instance cannot authenticate a single request. Reporting
			// healthy here would keep traffic flowing to a replica that 401s
			// everything.
			name: "redis reachable but no keys cached",
			probes: handlers.HealthProbes{
				Database: func(context.Context) error { return nil },
				Redis:    func(context.Context) error { return nil },
				Keys:     &fakeKeyCounter{cached: 0},
			},
			wantField: "keys",
			wantValue: "none cached",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, body := callHealth(t, healthApp(test.probes), "/health")

			if status != http.StatusServiceUnavailable {
				t.Fatalf("status = %d, want 503", status)
			}
			if body["status"] != "unhealthy" {
				t.Errorf("status = %v, want unhealthy", body["status"])
			}
			if body[test.wantField] != test.wantValue {
				t.Errorf("%s = %v, want %v", test.wantField, body[test.wantField], test.wantValue)
			}

			// The route is unauthenticated, so a driver error — which names
			// hosts, ports and sometimes credentials — must not reach it.
			for key, value := range body {
				text, ok := value.(string)
				if !ok {
					continue
				}
				if len(text) > 0 && (strings.Contains(text, "dial tcp") || strings.Contains(text, "10.0.0")) {
					t.Errorf("%s leaked the underlying error: %q", key, text)
				}
			}
		})
	}
}
