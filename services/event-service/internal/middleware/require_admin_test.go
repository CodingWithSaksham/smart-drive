package middleware_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"

	"github.com/gofiber/fiber/v3"
)

// newAdminTestApp mounts RequireAdmin on a write route behind a stand-in for
// JWT: the stand-in sets the same local the real middleware does, and nothing
// else.
//
// The real verifier is deliberately not in this chain. What is under test is
// what RequireAdmin does with the context it is handed — including the contexts
// the verifier would never produce — and borrowing the real one would mean
// every case here first had to be expressible as a signed token.
func newAdminTestApp(seed func(fiber.Ctx)) *fiber.App {
	app := fiber.New()

	api := app.Group("/v1")
	api.Use(func(c fiber.Ctx) error {
		if seed != nil {
			seed(c)
		}
		return c.Next()
	})
	api.Post("/", middleware.RequireAdmin(), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusCreated)
	})

	return app
}

// post drives one request through the app and returns the status plus the
// decoded body.
func post(t *testing.T, app *fiber.App) (int, map[string]any) {
	t.Helper()

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/v1/", nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		body = nil
	}
	return resp.StatusCode, body
}

func TestRequireAdmin(t *testing.T) {
	tests := []struct {
		name string
		// seed stands in for the token verifier, and is nil for the wiring
		// failure where no verifier ran at all.
		seed       func(fiber.Ctx)
		wantStatus int
		wantCode   string
	}{
		{
			name: "an administrator reaches the handler",
			seed: func(c fiber.Ctx) {
				c.Locals("user_id", testUser)
				c.Locals("is_admin", true)
			},
			wantStatus: fiber.StatusCreated,
		},
		{
			// The refusal this middleware exists for. The token is valid and
			// names a real user, so the answer is 403 and not 401.
			name: "an ordinary user is forbidden",
			seed: func(c fiber.Ctx) {
				c.Locals("user_id", testUser)
				c.Locals("is_admin", false)
			},
			wantStatus: fiber.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			// A caller with no role at all: the route is not behind the token
			// verifier, so there is nobody to describe and 403 would claim
			// otherwise.
			name:       "a caller with no role is unauthorized",
			seed:       func(c fiber.Ctx) { c.Locals("user_id", testUser) },
			wantStatus: fiber.StatusUnauthorized,
			wantCode:   "unauthorized",
		},
		{
			name:       "a request with nothing in the context is unauthorized",
			seed:       nil,
			wantStatus: fiber.StatusUnauthorized,
			wantCode:   "unauthorized",
		},
		{
			// A local of the wrong type is not a role, and whatever put it there
			// was not the verifier. The type assertion has to fail closed rather
			// than fall through to the zero value of bool, which would read as
			// "ordinary user" for a string that happens to look like a role.
			name:       "a role that is not a bool is unauthorized",
			seed:       func(c fiber.Ctx) { c.Locals("is_admin", "true") },
			wantStatus: fiber.StatusUnauthorized,
			wantCode:   "unauthorized",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, body := post(t, newAdminTestApp(test.seed))

			if status != test.wantStatus {
				t.Fatalf("status = %d, want %d (body %v)", status, test.wantStatus, body)
			}
			if test.wantCode != "" {
				if got := body["error"]; got != test.wantCode {
					t.Errorf("error = %v, want %q (body %v)", got, test.wantCode, body)
				}
			}
		})
	}
}
