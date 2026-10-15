package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

// TestTheServiceWiresStartsAndStops covers the one file nothing else can.
//
// `cmd/api` is the wiring: it reads configuration, opens the database, Redis and
// object storage, builds the service, registers every route and shuts down. It is
// also where a real defect lived undetected — a settings literal missing its
// bucket — because no test ever executed it. Coverage puts it at zero, and the
// handler tests cannot reach it: they construct the service themselves, with a
// bucket the binary did not have.
//
// It runs the real entrypoint with the environment the compose test profile
// provides, then cancels the context and expects it to come back. Being a `main`
// package test, it has to live beside `main`, not in `tests/`.
func TestTheServiceWiresStartsAndStops(t *testing.T) {
	// Every variable `config.Load` refuses to start without, plus the two the
	// client needs to build. A missing one is a skip rather than a failure: this
	// needs a database and a Redis, which the compose test profile supplies.
	for _, name := range []string{
		"DATABASE_URL", "REDIS_URL", "JWKS_URL", "B2_BUCKET",
		"SQS_JOB_QUEUE_URL", "SQS_RESULTS_QUEUE_URL",
	} {
		if os.Getenv(name) == "" {
			t.Skipf("%s is not set — this runs under the compose test profile", name)
		}
	}

	// Port 0 so the listen cannot collide with anything else on the machine; the
	// test never speaks to the service, only to its lifecycle.
	t.Setenv("PORT", "0")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(ctx) }()

	// Give it long enough to get through the wiring and bind, then stop it. The
	// point is that it reaches the listen and comes back on its own, not that it
	// serves anything.
	select {
	case err := <-done:
		t.Fatalf("the service returned before it was asked to stop: %v", err)
	case <-time.After(3 * time.Second):
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run returned %v on shutdown, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the service did not stop when its context was cancelled")
	}
}

// TestTheServiceRefusesToStartWithBadConfiguration covers the error branches of
// the wiring.
//
// Each is a deployment mistake, and the point of each is that it is caught here
// rather than at the first request: a service that starts against an unreachable
// database answers 503 to everything and looks healthy from the outside.
func TestTheServiceRefusesToStartWithBadConfiguration(t *testing.T) {
	good := map[string]string{
		"DATABASE_URL":          "postgres://smartdrive:smartdrive@postgres:5432/smartdrive_test?sslmode=disable",
		"REDIS_URL":             "redis://redis:6379/1",
		"JWKS_URL":              "http://auth-service:8081/jwks",
		"B2_BUCKET":             "smartdrive-event-photos",
		"SQS_JOB_QUEUE_URL":     "http://localhost:4566/000000000000/job-queue",
		"SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
	}

	tests := []struct {
		name      string
		overrides map[string]string
	}{
		{
			name:      "no database configured",
			overrides: map[string]string{"DATABASE_URL": ""},
		},
		{
			name:      "no key endpoint configured",
			overrides: map[string]string{"JWKS_URL": ""},
		},
		{
			name:      "a key endpoint that is not a URL",
			overrides: map[string]string{"JWKS_URL": "auth-service:8081/jwks"},
		},
		{
			name:      "no bucket configured",
			overrides: map[string]string{"B2_BUCKET": ""},
		},
		{
			name: "a bucket spelled as a URL",
			// Signed into every job, and the peer's contract refuses a location
			// with a scheme — so nothing would ever be publishable.
			overrides: map[string]string{"B2_BUCKET": "https://s3.example.com/bucket"},
		},
		{
			name:      "no queues configured",
			overrides: map[string]string{"SQS_JOB_QUEUE_URL": ""},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for name, value := range good {
				t.Setenv(name, value)
			}
			for name, value := range test.overrides {
				t.Setenv(name, value)
			}

			err := run(context.Background())
			if err == nil {
				t.Fatal("the service started with configuration it cannot work from")
			}
		})
	}
}

// TestTheServiceRefusesAnUnreachableRedis is the branch after the database: the
// pool opens and the cache does not.
func TestTheServiceRefusesAnUnreachableRedis(t *testing.T) {
	for name, value := range map[string]string{
		"DATABASE_URL":          os.Getenv("DATABASE_URL"),
		"REDIS_URL":             "redis://127.0.0.1:1",
		"JWKS_URL":              "http://auth-service:8081/jwks",
		"B2_BUCKET":             "smartdrive-event-photos",
		"SQS_JOB_QUEUE_URL":     "http://localhost:4566/000000000000/job-queue",
		"SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
	} {
		if value == "" {
			t.Skip("DATABASE_URL is not set — this runs under the compose test profile")
		}
		t.Setenv(name, value)
	}

	if err := run(context.Background()); err == nil {
		t.Fatal("the service started against a Redis it cannot reach")
	}
}

// TestTheServiceRefusesAnUnreachableDatabase is the one failure that needs a
// real dependency to fail: configuration that is well formed and a database that
// refuses it.
func TestTheServiceRefusesAnUnreachableDatabase(t *testing.T) {
	for name, value := range map[string]string{
		// Port 1 is refused immediately rather than hanging, so this stays fast.
		"DATABASE_URL":          "postgres://nobody:nobody@127.0.0.1:1/nothing?sslmode=disable",
		"REDIS_URL":             "redis://redis:6379/1",
		"JWKS_URL":              "http://auth-service:8081/jwks",
		"B2_BUCKET":             "smartdrive-event-photos",
		"SQS_JOB_QUEUE_URL":     "http://localhost:4566/000000000000/job-queue",
		"SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
	} {
		t.Setenv(name, value)
	}

	if err := run(context.Background()); err == nil {
		t.Fatal("the service started against a database it cannot reach")
	}
}

// TestTheErrorHandlerKeepsOneContract covers the handler that decides what a
// client sees when a route returns an error or panics.
//
// Without it Fiber answers in text/plain, so a service that returns JSON from
// every handler answers a 404 and a recovered panic in a different shape — and a
// client parsing the first has no reason to expect the second.
// TestAFailureWithNoOtherWitnessReachesTheLog covers the two failures whose only
// trace is a log line.
//
// A panic becomes a 500 that carries none of it, and an error the handler cannot
// describe becomes one deliberately. Answering is all either of them does: with
// nothing logged, a request fails, a client reads "internal server error", and no
// record anywhere says which route, which value, or which line.
func TestAFailureWithNoOtherWitnessReachesTheLog(t *testing.T) {
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Use(recoverMiddleware())
	app.Get("/panic", func(fiber.Ctx) error { panic("the map was nil") })
	app.Get("/error", func(fiber.Ctx) error { return errors.New("the database is on fire") })

	tests := []struct {
		name    string
		path    string
		wantLog string
		// wantStack is the panic case: a value with no stack says something broke
		// without saying where, which is most of what the log is for.
		wantStack bool
	}{
		{name: "a recovered panic", path: "/panic", wantLog: "the map was nil", wantStack: true},
		{name: "an error the handler cannot describe", path: "/error", wantLog: "the database is on fire"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var logged strings.Builder
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })

			resp, err := app.Test(httptest.NewRequest(http.MethodGet, test.path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("app.Test: %v", err)
			}
			t.Cleanup(func() { _ = resp.Body.Close() })

			if resp.StatusCode != fiber.StatusInternalServerError {
				t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusInternalServerError)
			}
			if !strings.Contains(logged.String(), test.wantLog) {
				t.Errorf("nothing in the log names %q: %q", test.wantLog, logged.String())
			}
			if test.wantStack && !strings.Contains(logged.String(), "goroutine") {
				t.Errorf("the panic was logged with no stack, so nothing says where it happened: %q", logged.String())
			}
		})
	}
}

func TestTheErrorHandlerKeepsOneContract(t *testing.T) {
	app := fiber.New(fiber.Config{ErrorHandler: customErrorHandler})
	app.Get("/fiber", func(fiber.Ctx) error {
		return fiber.NewError(fiber.StatusConflict, "that name is taken")
	})
	app.Get("/plain", func(fiber.Ctx) error {
		return errors.New("the database is on fire")
	})

	tests := []struct {
		name       string
		path       string
		wantStatus int
		wantError  string
		wantText   string
	}{
		{
			name:       "a fiber error keeps its status and its message",
			path:       "/fiber",
			wantStatus: fiber.StatusConflict,
			wantError:  "409",
			wantText:   "that name is taken",
		},
		{
			// An error the framework did not build says nothing about itself:
			// its text can name a host, a table or a key, and it goes to the log
			// rather than to the client.
			name:       "anything else is an opaque 500",
			path:       "/plain",
			wantStatus: fiber.StatusInternalServerError,
			wantError:  "500",
			wantText:   "Internal Server Error",
		},
		{
			name:       "an unrouted path answers in the same shape",
			path:       "/nothing-here",
			wantStatus: fiber.StatusNotFound,
			wantError:  "404",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resp, err := app.Test(httptest.NewRequest(http.MethodGet, test.path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("app.Test: %v", err)
			}
			t.Cleanup(func() { _ = resp.Body.Close() })

			if resp.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, test.wantStatus)
			}
			if ct := resp.Header.Get(fiber.HeaderContentType); !strings.HasPrefix(ct, fiber.MIMEApplicationJSON) {
				t.Errorf("content type = %q, want JSON", ct)
			}

			var body struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
				t.Fatalf("the body is not JSON: %v", err)
			}
			if body.Error != test.wantError {
				t.Errorf("error = %q, want %q", body.Error, test.wantError)
			}
			if test.wantText != "" && body.Message != test.wantText {
				t.Errorf("message = %q, want %q", body.Message, test.wantText)
			}
			if strings.Contains(body.Message, "on fire") {
				t.Error("the internal error's text reached the client")
			}
		})
	}
}
