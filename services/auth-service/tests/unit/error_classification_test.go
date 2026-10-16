package unit_test

// The two halves of one defect, held apart: a failure behind the service is
// reported as the service failing, and the text of that failure never reaches a
// body.
//
// A service error wraps whatever broke underneath it, and what breaks is a
// driver — so its text is built from the connection config and names the host,
// the port, and sometimes the user and the password. Every route below answers
// an unauthenticated caller. The status is the caller's whole answer; the text
// would tell a stranger where the database is. /ready closed the same leak by
// rendering the error's type for the operator and never its text, and these
// routes answer the same rule.
//
// The other half is the status itself. A caller told 401 for a lookup that
// failed throws away a refresh token that is still good and re-authenticates
// against a dependency that is already broken, so "the account is gone" and
// "the lookup is broken" are asserted as different answers.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
)

// driverText is a repository failure as it reaches a handler: the service's own
// label, then the wrapped driver error, which is built from the connection
// config. This is the text the branch's /ready fix stopped rendering.
const driverText = `failed to find user: dial tcp 10.11.12.13:5432: connect: connection refused: ` +
	`password authentication failed for user "smartdrive"`

// driverFragments are the pieces of it that may not appear in a response. The
// host and port are the ones the pool was opened with, so any of them in a body
// hands an anonymous caller the address of a store this service owns.
var driverFragments = []string{
	"dial tcp", "10.11.12.13", "5432", "connection refused", "password authentication", "smartdrive",
}

func assertNoDriverText(t *testing.T, where string, body []byte) {
	t.Helper()

	for _, fragment := range driverFragments {
		if strings.Contains(string(body), fragment) {
			t.Errorf("%s: the body carries %q: %s", where, fragment, body)
		}
	}
}

// ─── The user lookup RequireAuth runs ────────────────────────────────────────

// absentUserLookup is the repository reporting that the account the token names
// does not exist — its own sentinel, not an infrastructure failure.
type absentUserLookup struct{}

func (absentUserLookup) FindByID(uuid.UUID) (*models.User, error) {
	return nil, repository.ErrUserNotFound
}

// brokenUserLookup is the repository reporting that it could not answer at all.
// The error is a field so each case can carry its own failure.
type brokenUserLookup struct{ err error }

func (l brokenUserLookup) FindByID(uuid.UUID) (*models.User, error) { return nil, l.err }

// TestRequireAuthClassifiesTheUserLookupFailure is the middleware's half. Both
// rows are a lookup that returned an error; only one of them is about the
// caller.
//
// Breaks if: the single 401 branch comes back (the broken-lookup row answers 401
// and the account is reported missing), or a lookup failure starts rendering the
// repository's own text into the body.
func TestRequireAuthClassifiesTheUserLookupFailure(t *testing.T) {
	t.Parallel()

	jwtService := setupJWTService(t)
	user := &models.User{ID: uuid.New(), Email: "lookup@example.com", Role: models.RoleUser}

	accessToken, err := jwtService.GenerateAccessToken(user)
	if err != nil {
		t.Fatalf("GenerateAccessToken: %v", err)
	}

	// The typed-error lookup: a struct field so the failure keeps its text.
	for _, tc := range []struct {
		name       string
		lookup     interfaces.UserLookup
		wantStatus int
		wantCode   string
	}{
		{
			// The control. A fix that answered 503 for everything would pass the
			// row below and tell a client with a token for a deleted account to
			// keep retrying forever.
			name:       "the account the token names is gone",
			lookup:     absentUserLookup{},
			wantStatus: http.StatusUnauthorized,
			wantCode:   "unauthorized",
		},
		{
			name:       "the lookup itself failed",
			lookup:     brokenUserLookup{err: errors.New(driverText)},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "service_unavailable",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			app.Get("/v1/me",
				middleware.NewAuthMiddleware(jwtService, tc.lookup).RequireAuth(),
				func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).JSON(fiber.Map{"ok": true}) })

			req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
			req.Header.Set(fiber.HeaderAuthorization, "Bearer "+accessToken)

			resp := do(t, app, req)
			body := rawBody(t, resp)

			assertStatus(t, tc.wantStatus, resp.StatusCode)

			var decoded models.ErrorResponse
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("decode body %q: %v", body, err)
			}
			if decoded.Error != tc.wantCode {
				t.Errorf("error code = %q, want %q (body %s)", decoded.Error, tc.wantCode, body)
			}
			assertNoDriverText(t, tc.name, body)
		})
	}
}

// ─── What a handler does with a service error ────────────────────────────────

// TestHandlerBodiesCarryNoDriverText walks every route that can answer an
// internal failure with the same wrapped driver error and asserts the text stays
// out of the body. It is one test rather than six because the defect is one
// decision repeated: each site made its own choice to render err.Error().
//
// Breaks if: any of these handlers goes back to utils.InternalError(c,
// err.Error()), or a new internal-failure path renders the error's text.
func TestHandlerBodiesCarryNoDriverText(t *testing.T) {
	t.Parallel()

	rows := []struct {
		name   string
		path   string
		body   map[string]string
		route  func(*handlers.AuthHandler) fiber.Handler
		expect func(*MockAuthService)
	}{
		{
			"register", "/register",
			map[string]string{"email": "new@example.com", "password": "securepass"},
			func(h *handlers.AuthHandler) fiber.Handler { return h.Register },
			func(s *MockAuthService) {
				s.On("Register", mock.Anything, mock.Anything).Return(errors.New(driverText))
			},
		},
		{
			"verify-otp", "/verify-otp",
			map[string]string{"email": "user@example.com", "otp": "123456"},
			func(h *handlers.AuthHandler) fiber.Handler { return h.VerifyOTP },
			func(s *MockAuthService) {
				s.On("VerifyOTP", mock.Anything, mock.Anything).Return(nil, errors.New(driverText))
			},
		},
		{
			"resend-otp", "/resend-otp",
			map[string]string{"email": "user@example.com"},
			func(h *handlers.AuthHandler) fiber.Handler { return h.ResendOTP },
			func(s *MockAuthService) { s.On("ResendOTP", mock.Anything).Return(errors.New(driverText)) },
		},
		{
			"login", "/login",
			map[string]string{"email": "user@example.com", "password": "securepass"},
			func(h *handlers.AuthHandler) fiber.Handler { return h.Login },
			func(s *MockAuthService) {
				s.On("Login", mock.Anything, mock.Anything).Return(nil, errors.New(driverText))
			},
		},
		{
			"refresh", "/refresh",
			map[string]string{"refresh_token": "header.refresh.sig"},
			func(h *handlers.AuthHandler) fiber.Handler { return h.RefreshToken },
			func(s *MockAuthService) {
				s.On("RefreshToken", mock.Anything).Return(nil, errors.New(driverText))
			},
		},
		{
			"logout", "/logout",
			map[string]string{"refresh_token": "header.refresh.sig"},
			func(h *handlers.AuthHandler) fiber.Handler { return h.Logout },
			func(s *MockAuthService) {
				s.On("Logout", mock.Anything).Return(uuid.Nil, errors.New(driverText))
			},
		},
	}

	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := new(MockAuthService)
			tc.expect(svc)
			h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)

			resp := do(t, newApp(http.MethodPost, tc.path, tc.route(h)), postJSON(t, tc.path, tc.body))
			body := rawBody(t, resp)

			// 500 is the whole answer for every row: the text being gone is only
			// half the fix, and an internal failure that stopped being a 5xx
			// would be a worse bug than the leak.
			assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
			assertNoDriverText(t, tc.name, body)
		})
	}
}

// TestRefreshTokenKeepsTheCallersOwnRefusalsAsUnauthorized is the classification
// half for the one route that mapped *every* service error to 401. The rows are
// the refusals the service produces for a bad token; the last one is the failure
// that is not the caller's — it must not be reported as a credential they got
// wrong.
//
// Breaks if: the RefreshToken handler goes back to answering 401 for a service
// error it cannot attribute to the caller.
func TestRefreshTokenKeepsTheCallersOwnRefusalsAsUnauthorized(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{"a token the validator refuses", errors.New("invalid refresh token"), http.StatusUnauthorized, "unauthorized"},
		{"an access token sent as a refresh token", errors.New("invalid token type"), http.StatusUnauthorized, "unauthorized"},
		{"a token no row matches", errors.New("refresh token not found"), http.StatusUnauthorized, "unauthorized"},
		{"a row that has expired", errors.New("refresh token expired"), http.StatusUnauthorized, "unauthorized"},
		{"the account the token names is gone", errors.New("user not found"), http.StatusUnauthorized, "unauthorized"},
		{
			// The row this test exists for: the store underneath failed. 401
			// sends the client to re-authenticate against the broken thing.
			name:       "the store underneath failed",
			err:        errors.New("failed to find refresh token: " + driverText),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal_error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := new(MockAuthService)
			svc.On("RefreshToken", mock.Anything).Return((*models.AuthResponse)(nil), tc.err)

			h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
			resp := do(t, newApp(http.MethodPost, "/refresh", h.RefreshToken),
				postJSON(t, "/refresh", map[string]string{"refresh_token": "header.refresh.sig"}))
			body := rawBody(t, resp)

			assertStatus(t, tc.wantStatus, resp.StatusCode)

			var decoded models.ErrorResponse
			if err := json.Unmarshal(body, &decoded); err != nil {
				t.Fatalf("decode body %q: %v", body, err)
			}
			if decoded.Error != tc.wantCode {
				t.Errorf("error code = %q, want %q (body %s)", decoded.Error, tc.wantCode, body)
			}
			assertNoDriverText(t, tc.name, body)
		})
	}
}
