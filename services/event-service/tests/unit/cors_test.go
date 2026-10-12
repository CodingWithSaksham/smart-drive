package unit_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"

	"github.com/gofiber/fiber/v3"
)

// frontendOrigin is the origin the service is configured to allow.
const frontendOrigin = "http://localhost:5173"

// corsApp mirrors main.go's ordering: CORS is registered before the group that
// requires a token.
func corsApp() *fiber.App {
	app := fiber.New()
	app.Use(middleware.ConfigureCORS(frontendOrigin))

	api := app.Group("/api/v1/events")
	api.Use(middleware.JWT(trustedStore()))
	api.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	return app
}

func preflight(t *testing.T, app *fiber.App, origin string) *http.Response {
	t.Helper()

	req := httptest.NewRequest(http.MethodOptions, "/api/v1/events/", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	req.Header.Set("Access-Control-Request-Method", http.MethodGet)
	req.Header.Set("Access-Control-Request-Headers", "authorization")

	resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestPreflightIsAnsweredWithoutAToken is the ordering test.
//
// A preflight carries no Authorization header — the browser has not sent the
// real request yet — so if the CORS middleware runs after the JWT middleware,
// every preflight is refused as unauthenticated. The browser then reports a CORS
// failure, which says nothing about the cause, and the whole API is unreachable
// from the frontend while every server-side test still passes.
func TestPreflightIsAnsweredWithoutAToken(t *testing.T) {
	resp := preflight(t, corsApp(), frontendOrigin)

	if resp.StatusCode != fiber.StatusNoContent {
		t.Fatalf("status = %d, want %d — the preflight reached the JWT middleware instead of being answered",
			resp.StatusCode, fiber.StatusNoContent)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != frontendOrigin {
		t.Errorf("Access-Control-Allow-Origin = %q, want %q", got, frontendOrigin)
	}
	if got := resp.Header.Get("Access-Control-Allow-Headers"); got == "" {
		t.Error("the preflight was answered with no Access-Control-Allow-Headers, so Authorization is not allowed")
	}
}

// TestAnUnknownOriginIsNotAllowed checks the other direction: the allow-list is
// one origin, not a wildcard.
func TestAnUnknownOriginIsNotAllowed(t *testing.T) {
	resp := preflight(t, corsApp(), "https://evil.example")

	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("Access-Control-Allow-Origin = %q for an origin that is not configured", got)
	}
}
