package app_test

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/app"

	"github.com/gofiber/fiber/v3"
)

// TestAFailureWithNoOtherWitnessReachesTheLog covers the two failures whose only
// trace is a log line.
//
// A panic becomes a 500 that carries none of it, and an error the handler cannot
// describe becomes one deliberately. Answering is all either of them does: with
// nothing logged, a request fails, a client reads "internal server error", and no
// record anywhere says which route, which value, or which line.
func TestAFailureWithNoOtherWitnessReachesTheLog(t *testing.T) {
	server := fiber.New(fiber.Config{ErrorHandler: app.CustomErrorHandler})
	server.Use(app.RecoverMiddleware())
	server.Get("/panic", func(fiber.Ctx) error { panic("the map was nil") })
	server.Get("/error", func(fiber.Ctx) error { return errors.New("the database is on fire") })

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

			resp, err := server.Test(httptest.NewRequest(http.MethodGet, test.path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("Test: %v", err)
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

// TestTheErrorHandlerKeepsOneContract covers the handler that decides what a
// client sees when a route returns an error or panics.
//
// Without it Fiber answers in text/plain, so a service that returns JSON from
// every handler answers a 404 and a recovered panic in a different shape — and a
// client parsing the first has no reason to expect the second.
func TestTheErrorHandlerKeepsOneContract(t *testing.T) {
	server := fiber.New(fiber.Config{ErrorHandler: app.CustomErrorHandler})
	server.Get("/fiber", func(fiber.Ctx) error {
		return fiber.NewError(fiber.StatusConflict, "that name is taken")
	})
	server.Get("/plain", func(fiber.Ctx) error {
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
			resp, err := server.Test(httptest.NewRequest(http.MethodGet, test.path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
			if err != nil {
				t.Fatalf("Test: %v", err)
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
