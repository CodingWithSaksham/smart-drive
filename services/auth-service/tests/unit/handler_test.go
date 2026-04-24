package unit_test

// Handler unit tests — every route, every branch, every cache path.
//
// Design:
//   - MockAuthService implements interfaces.AuthServiceInterface
//   - Each test wires a real miniredis instance so cache logic is exercised
//     against an actual Redis-protocol server (no mocking of Redis itself)
//   - newApp() always mounts recover.New() matching production setup
//
// Fiber v3 behaviours validated here:
//   - Bind().JSON() does NOT enforce Content-Type; wrong/missing CT with valid
//     JSON parses fine. Malformed JSON always → 400.
//   - Panics in handlers are NOT caught by ErrorHandler — only recover.New().

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type MockAuthService struct {
	RegisterErr error

	VerifyOTPResp *models.AuthResponse
	VerifyOTPErr  error

	ResendOTPErr error

	LoginResp *models.AuthResponse
	LoginErr  error

	RefreshTokenResp *models.AuthResponse
	RefreshTokenErr  error

	LogoutErr error

	GoogleOAuthLoginResp *models.AuthResponse
	GoogleOAuthLoginErr  error
}

func (m *MockAuthService) Register(_ context.Context, _, _ string) error {
	return m.RegisterErr
}

func (m *MockAuthService) VerifyOTP(_ context.Context, _, _ string) (*models.AuthResponse, error) {
	return m.VerifyOTPResp, m.VerifyOTPErr
}

func (m *MockAuthService) ResendOTP(_ context.Context, _ string) error {
	return m.ResendOTPErr
}

func (m *MockAuthService) Login(_ context.Context, _, _ string) (*models.AuthResponse, error) {
	return m.LoginResp, m.LoginErr
}

func (m *MockAuthService) RefreshToken(_ context.Context, _ string) (*models.AuthResponse, error) {
	return m.RefreshTokenResp, m.RefreshTokenErr
}

func (m *MockAuthService) Logout(_ context.Context, _ string) error {
	return m.LogoutErr
}

func (m *MockAuthService) GoogleOAuthLogin(_ context.Context, _ string) (*models.AuthResponse, error) {
	return m.GoogleOAuthLoginResp, m.GoogleOAuthLoginErr
}

var _ interfaces.AuthServiceInterface = (*MockAuthService)(nil)

type MockJWKSProvider struct {
	JWKSResp *service.JWKS
	JWKSErr  error
}

func (m *MockJWKSProvider) GetJWKS() (*service.JWKS, error) {
	return m.JWKSResp, m.JWKSErr
}

// newMiniRedis starts an in-process Redis server and returns the client + server.
// The server is automatically closed when the test finishes.
func newMiniRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { client.Close() })
	return mr, client
}

// newApp builds a minimal Fiber app with panic recovery and mounts handler at
// method+path. cacheTTL=0 disables caching (passes nil redis).
func newApp(method, path string, handler fiber.Handler) *fiber.App {
	app := fiber.New(fiber.Config{
		ErrorHandler: func(c fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			if e, ok := err.(*fiber.Error); ok {
				code = e.Code
			}
			return c.Status(code).JSON(fiber.Map{"error": err.Error()})
		},
	})
	app.Use(recover.New())
	app.Add([]string{method}, path, handler)
	return app
}

func postJSON(t *testing.T, path string, v any) *http.Request {
	t.Helper()
	b, _ := json.Marshal(v)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	return req
}

func getReq(path string) *http.Request {
	return httptest.NewRequest(http.MethodGet, path, nil)
}

func do(t *testing.T, app *fiber.App, req *http.Request) *http.Response {
	t.Helper()
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	return resp
}

func readBody(t *testing.T, resp *http.Response, v any) []byte {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("unmarshal %q: %v", b, err)
	}
	return b
}

func rawBody(t *testing.T, resp *http.Response) []byte {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return b
}

func assertStatus(t *testing.T, want, got int) {
	t.Helper()
	if got != want {
		t.Errorf("status: want %d, got %d", want, got)
	}
}

// sampleAuthResp returns a populated AuthResponse for happy-path mocks.
func sampleAuthResp() *models.AuthResponse {
	pw := "bcrypt_hash"
	return &models.AuthResponse{
		AccessToken:  "header.payload.sig",
		RefreshToken: "header.refresh.sig",
		TokenType:    "Bearer",
		ExpiresIn:    900,
		User: &models.User{
			ID:            uuid.New(),
			Email:         "user@example.com",
			PasswordHash:  &pw,
			EmailVerified: true,
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		},
	}
}

func TestRegisterHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(svc, rc, 15*time.Minute)
		return newApp(http.MethodPost, "/register", h.Register)
	}

	validBody := map[string]string{"email": "new@example.com", "password": "securepass"}

	t.Run("success — 200 with OTP message", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{}), postJSON(t, "/register", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if !strings.Contains(body["message"], "OTP sent") {
			t.Errorf("unexpected message: %q", body["message"])
		}
	})

	t.Run("duplicate email — 409 email_exists", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{RegisterErr: errors.New("email already registered")}),
			postJSON(t, "/register", validBody))
		assertStatus(t, http.StatusConflict, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "email_exists" {
			t.Errorf("want email_exists, got %q", body["error"])
		}
		if body["message"] == "" {
			t.Error("message must be non-empty")
		}
	})

	t.Run("non-conflict service error — 500", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{RegisterErr: errors.New("db timeout")}),
			postJSON(t, "/register", validBody))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("JSON array instead of object — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`["email","password"]`))
		req.Header.Set("Content-Type", "application/json")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("numeric values for string fields — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`{"email":12345,"password":99999}`))
		req.Header.Set("Content-Type", "application/json")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("text/plain with valid JSON — Fiber parses it (200)", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`{"email":"a@b.com","password":"pass1234"}`))
		req.Header.Set("Content-Type", "text/plain")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("text/plain with malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader("not json"))
		req.Header.Set("Content-Type", "text/plain")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("extra unknown fields ignored — 200", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`{"email":"a@b.com","password":"pass1234","admin":true}`))
		req.Header.Set("Content-Type", "application/json")
		resp := do(t, mk(&MockAuthService{}), req)
		assertStatus(t, http.StatusOK, resp.StatusCode)
	})
}

// VerifyOTP

func TestVerifyOTPHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) (*fiber.App, *miniredis.Miniredis) {
		mr, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(svc, rc, 15*time.Minute)
		return newApp(http.MethodPost, "/verify-otp", h.VerifyOTP), mr
	}

	validBody := map[string]string{"email": "user@example.com", "otp": "123456"}

	t.Run("success — 200 with AuthResponse", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{VerifyOTPResp: sampleAuthResp()})
		resp := do(t, app, postJSON(t, "/verify-otp", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body models.AuthResponse
		readBody(t, resp, &body)
		if body.AccessToken == "" || body.RefreshToken == "" {
			t.Error("both tokens must be present")
		}
		if body.TokenType != "Bearer" {
			t.Errorf("TokenType: want Bearer, got %q", body.TokenType)
		}
	})

	t.Run("success — user profile is cached in Redis after verification", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		mr, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{VerifyOTPResp: auth}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/verify-otp", h.VerifyOTP)

		do(t, app, postJSON(t, "/verify-otp", validBody))

		key := "user_profile:" + auth.User.ID.String()
		if !mr.Exists(key) {
			t.Errorf("user profile must be cached at %q after VerifyOTP", key)
		}
	})

	t.Run("success — cached profile TTL equals userCacheTTL", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		mr, rc := newMiniRedis(t)
		const ttl = 15 * time.Minute
		h := handlers.NewAuthHandler(&MockAuthService{VerifyOTPResp: auth}, rc, ttl)
		app := newApp(http.MethodPost, "/verify-otp", h.VerifyOTP)

		do(t, app, postJSON(t, "/verify-otp", validBody))

		key := "user_profile:" + auth.User.ID.String()
		gotTTL := mr.TTL(key)
		// Allow 2s slop for test execution time
		if gotTTL < ttl-2*time.Second || gotTTL > ttl {
			t.Errorf("cached TTL %v, want ~%v", gotTTL, ttl)
		}
	})

	t.Run("success — password hash absent from HTTP response", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{VerifyOTPResp: sampleAuthResp()})
		resp := do(t, app, postJSON(t, "/verify-otp", validBody))
		b := rawBody(t, resp)
		if strings.Contains(string(b), "bcrypt_hash") {
			t.Errorf("password hash value must not appear: %s", b)
		}
	})

	t.Run("invalid OTP — 400 invalid_otp", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{VerifyOTPErr: errors.New("invalid OTP")})
		resp := do(t, app, postJSON(t, "/verify-otp", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "invalid_otp" {
			t.Errorf("want invalid_otp, got %q", body["error"])
		}
	})

	t.Run("OTP expired or not found — 400 invalid_otp", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{VerifyOTPErr: errors.New("OTP expired or not found")})
		resp := do(t, app, postJSON(t, "/verify-otp", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("too many attempts — 429 too_many_attempts", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{
			VerifyOTPErr: errors.New("too many failed attempts, please request a new OTP"),
		})
		resp := do(t, app, postJSON(t, "/verify-otp", validBody))
		assertStatus(t, http.StatusTooManyRequests, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "too_many_attempts" {
			t.Errorf("want too_many_attempts, got %q", body["error"])
		}
	})

	t.Run("service error — 500 and nothing cached", func(t *testing.T) {
		t.Parallel()
		mr, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{VerifyOTPErr: errors.New("redis timeout")}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/verify-otp", h.VerifyOTP)
		do(t, app, postJSON(t, "/verify-otp", validBody))

		keys := mr.Keys()
		if len(keys) != 0 {
			t.Errorf("nothing should be cached on error, found keys: %v", keys)
		}
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{})
		req := httptest.NewRequest("POST", "/verify-otp", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{})
		req := httptest.NewRequest("POST", "/verify-otp", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})
}

// ResendOTP

func TestResendOTPHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(svc, rc, 15*time.Minute)
		return newApp(http.MethodPost, "/resend-otp", h.ResendOTP)
	}

	validBody := map[string]string{"email": "user@example.com"}

	t.Run("success — 200", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{}), postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if !strings.Contains(body["message"], "OTP resent") {
			t.Errorf("unexpected message: %q", body["message"])
		}
	})

	t.Run("user not found — 404 user_not_found", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{ResendOTPErr: errors.New("user not found")}),
			postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusNotFound, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "user_not_found" {
			t.Errorf("want user_not_found, got %q", body["error"])
		}
	})

	t.Run("already verified — 400 already_verified", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{ResendOTPErr: errors.New("email already verified")}),
			postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "already_verified" {
			t.Errorf("want already_verified, got %q", body["error"])
		}
	})

	t.Run("SMTP failure — 500", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{ResendOTPErr: errors.New("smtp dial timeout")}),
			postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/resend-otp", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(&MockAuthService{}), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/resend-otp", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(&MockAuthService{}), req).StatusCode)
	})
}

// Login

func TestLoginHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) (*fiber.App, *miniredis.Miniredis) {
		mr, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(svc, rc, 15*time.Minute)
		return newApp(http.MethodPost, "/login", h.Login), mr
	}

	validBody := map[string]string{"email": "user@example.com", "password": "securepass"}

	t.Run("success — 200 with tokens and user", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{LoginResp: sampleAuthResp()})
		resp := do(t, app, postJSON(t, "/login", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body models.AuthResponse
		readBody(t, resp, &body)
		if body.AccessToken == "" || body.RefreshToken == "" {
			t.Error("both tokens must be present")
		}
		if body.User == nil {
			t.Error("user must be present")
		}
	})

	t.Run("success — user profile cached in Redis after login", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		mr, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{LoginResp: auth}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/login", h.Login)

		do(t, app, postJSON(t, "/login", validBody))

		key := "user_profile:" + auth.User.ID.String()
		if !mr.Exists(key) {
			t.Errorf("user profile must be cached at %q after Login", key)
		}
	})

	t.Run("success — password hash absent from response", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{LoginResp: sampleAuthResp()})
		resp := do(t, app, postJSON(t, "/login", validBody))
		b := rawBody(t, resp)
		if strings.Contains(string(b), "bcrypt_hash") {
			t.Errorf("password hash must not appear: %s", b)
		}
	})

	t.Run("wrong credentials — 401 unauthorized", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{LoginErr: errors.New("invalid email or password")})
		resp := do(t, app, postJSON(t, "/login", validBody))
		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "unauthorized" {
			t.Errorf("want unauthorized, got %q", body["error"])
		}
	})

	t.Run("wrong credentials — response does not reveal whether email exists", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{LoginErr: errors.New("invalid email or password")})
		resp := do(t, app, postJSON(t, "/login", validBody))
		b := rawBody(t, resp)
		if strings.Contains(strings.ToLower(string(b)), "not found") {
			t.Errorf("must not leak user existence: %s", b)
		}
	})

	t.Run("email not verified — 403 email_not_verified", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{
			LoginErr: errors.New("email not verified, please verify your email first"),
		})
		resp := do(t, app, postJSON(t, "/login", validBody))
		assertStatus(t, http.StatusForbidden, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "email_not_verified" {
			t.Errorf("want email_not_verified, got %q", body["error"])
		}
	})

	t.Run("failed login — nothing cached in Redis", func(t *testing.T) {
		t.Parallel()
		mr, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{LoginErr: errors.New("invalid email or password")}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/login", h.Login)
		do(t, app, postJSON(t, "/login", validBody))

		keys := mr.Keys()
		if len(keys) != 0 {
			t.Errorf("nothing should be cached on failed login, found: %v", keys)
		}
	})

	t.Run("internal service error — 500", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{LoginErr: errors.New("db query timeout")})
		assertStatus(t, http.StatusInternalServerError,
			do(t, app, postJSON(t, "/login", validBody)).StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{})
		req := httptest.NewRequest("POST", "/login", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		app, _ := mk(&MockAuthService{})
		req := httptest.NewRequest("POST", "/login", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})
}

// ─── RefreshToken ─────────────────────────────────────────────────────────────

func TestRefreshTokenHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(svc, rc, 15*time.Minute)
		return newApp(http.MethodPost, "/refresh", h.RefreshToken)
	}

	validBody := map[string]string{"refresh_token": "header.refresh.sig"}

	t.Run("success — 200 with new token pair", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{RefreshTokenResp: sampleAuthResp()}),
			postJSON(t, "/refresh", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body models.AuthResponse
		readBody(t, resp, &body)
		if body.AccessToken == "" || body.RefreshToken == "" {
			t.Error("both tokens must be present after refresh")
		}
	})

	for _, tc := range []struct{ name, msg string }{
		{"invalid token", "invalid refresh token"},
		{"expired token", "refresh token expired"},
		{"revoked token", "refresh token not found"},
		{"wrong type", "invalid token type"},
		{"user deleted", "user not found"},
		{"bad user ID in claims", "invalid user ID in token"},
	} {
		tc := tc
		t.Run(tc.name+" — 401", func(t *testing.T) {
			t.Parallel()
			resp := do(t, mk(&MockAuthService{RefreshTokenErr: errors.New(tc.msg)}),
				postJSON(t, "/refresh", validBody))
			assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
			var body map[string]string
			readBody(t, resp, &body)
			if body["error"] != "unauthorized" {
				t.Errorf("want unauthorized, got %q", body["error"])
			}
		})
	}

	t.Run("empty refresh_token — service called, mock returns 401", func(t *testing.T) {
		t.Parallel()
		resp := do(t, mk(&MockAuthService{RefreshTokenErr: errors.New("invalid refresh token")}),
			postJSON(t, "/refresh", map[string]string{"refresh_token": ""}))
		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/refresh", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(&MockAuthService{}), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/refresh", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(&MockAuthService{}), req).StatusCode)
	})
}

// Logout

func TestLogoutHandler(t *testing.T) {
	t.Parallel()

	validBody := map[string]string{"refresh_token": "header.refresh.sig"}

	t.Run("success — 200 with logged-out message", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		resp := do(t, app, postJSON(t, "/logout", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if !strings.Contains(body["message"], "Logged out") {
			t.Errorf("unexpected message: %q", body["message"])
		}
	})

	t.Run("logout evicts user cache when userID is in Locals", func(t *testing.T) {
		t.Parallel()
		userID := uuid.New()
		mr, rc := newMiniRedis(t)

		// Pre-seed a cache entry
		mr.Set("user_profile:"+userID.String(), `{"id":"`+userID.String()+`","email":"x@x.com"}`)

		h := handlers.NewAuthHandler(&MockAuthService{}, rc, 15*time.Minute)
		app := fiber.New()
		app.Use(recover.New())
		// Simulate middleware injecting userID
		app.Post("/logout", func(c fiber.Ctx) error {
			c.Locals("userID", userID.String())
			return c.Next()
		}, h.Logout)

		do(t, app, postJSON(t, "/logout", validBody))

		if mr.Exists("user_profile:" + userID.String()) {
			t.Error("cached user profile must be evicted on logout")
		}
	})

	t.Run("logout without userID in Locals — cache untouched, still 200", func(t *testing.T) {
		t.Parallel()
		mr, rc := newMiniRedis(t)
		mr.Set("user_profile:some-id", `{"id":"some-id"}`)

		h := handlers.NewAuthHandler(&MockAuthService{}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)

		resp := do(t, app, postJSON(t, "/logout", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		// Entry must still exist since no userID was in Locals
		if !mr.Exists("user_profile:some-id") {
			t.Error("unrelated cache entry must not be touched when no userID in Locals")
		}
	})

	t.Run("service error — 500", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{LogoutErr: errors.New("db error")}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		assertStatus(t, http.StatusInternalServerError,
			do(t, app, postJSON(t, "/logout", validBody)).StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		req := httptest.NewRequest("POST", "/logout", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(&MockAuthService{}, rc, 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		req := httptest.NewRequest("POST", "/logout", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})
}

// GetMe

func TestGetMeHandler(t *testing.T) {
	t.Parallel()

	// buildApp mounts fake-auth middleware to inject user into Locals, then GetMe.
	buildApp := func(user *models.User, rc *redis.Client, ttl time.Duration) *fiber.App {
		h := handlers.NewAuthHandler(&MockAuthService{}, rc, ttl)
		app := fiber.New(fiber.Config{
			ErrorHandler: func(c fiber.Ctx, err error) error {
				return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": err.Error()})
			},
		})
		app.Use(recover.New())
		app.Get("/me", func(c fiber.Ctx) error {
			if user != nil {
				c.Locals("user", user)
			}
			return c.Next()
		}, h.GetMe)
		return app
	}

	t.Run("cache miss — serves user from Locals and caches it", func(t *testing.T) {
		t.Parallel()
		mr, rc := newMiniRedis(t)
		user := &models.User{ID: uuid.New(), Email: "me@example.com", EmailVerified: true}
		app := buildApp(user, rc, 15*time.Minute)

		resp := do(t, app, getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)

		var body models.User
		readBody(t, resp, &body)
		if body.Email != "me@example.com" {
			t.Errorf("want email=me@example.com, got %q", body.Email)
		}
		// Must now be in cache
		if !mr.Exists("user_profile:" + user.ID.String()) {
			t.Error("user must be cached after first /me call (cache miss)")
		}
	})

	t.Run("cache hit — serves user from Redis, not Locals", func(t *testing.T) {
		t.Parallel()
		mr, rc := newMiniRedis(t)

		userID := uuid.New()
		// Seed cache with a different email than what Locals would have
		cachedUser := &models.User{ID: userID, Email: "from-cache@example.com", EmailVerified: true}
		cachedJSON, _ := json.Marshal(cachedUser)
		mr.Set("user_profile:"+userID.String(), string(cachedJSON))

		// Locals has a different email — if cache wins, we get "from-cache"
		localsUser := &models.User{ID: userID, Email: "from-db@example.com"}
		app := buildApp(localsUser, rc, 15*time.Minute)

		resp := do(t, app, getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)

		var body models.User
		readBody(t, resp, &body)
		if body.Email != "from-cache@example.com" {
			t.Errorf("want from-cache@example.com (cache hit), got %q", body.Email)
		}
	})

	t.Run("cache disabled (nil redis) — serves from Locals", func(t *testing.T) {
		t.Parallel()
		user := &models.User{ID: uuid.New(), Email: "me@example.com", EmailVerified: true}
		app := buildApp(user, nil, 0) // nil redis disables caching
		resp := do(t, app, getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body models.User
		readBody(t, resp, &body)
		if body.Email != "me@example.com" {
			t.Errorf("want me@example.com, got %q", body.Email)
		}
	})

	t.Run("no user in Locals — panic caught by recover → 500", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		resp := do(t, buildApp(nil, rc, 15*time.Minute), getReq("/me"))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("password hash absent from response", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		pw := "should_not_appear"
		user := &models.User{ID: uuid.New(), Email: "me@example.com", PasswordHash: &pw}
		resp := do(t, buildApp(user, rc, 15*time.Minute), getReq("/me"))
		b := rawBody(t, resp)
		if strings.Contains(string(b), "should_not_appear") {
			t.Errorf("password hash must not appear: %s", b)
		}
	})

	t.Run("email_verified field present and correct", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		user := &models.User{ID: uuid.New(), Email: "me@example.com", EmailVerified: true}
		resp := do(t, buildApp(user, rc, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if body["email_verified"] != true {
			t.Errorf("email_verified: want true, got %v", body["email_verified"])
		}
	})

	t.Run("oauth_provider omitted when nil", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		user := &models.User{ID: uuid.New(), Email: "me@example.com", OAuthProvider: nil}
		resp := do(t, buildApp(user, rc, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if _, ok := body["oauth_provider"]; ok {
			t.Error("oauth_provider must be omitted when nil")
		}
	})

	t.Run("oauth_provider present when set", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		p := "google"
		user := &models.User{ID: uuid.New(), Email: "me@example.com", OAuthProvider: &p}
		resp := do(t, buildApp(user, rc, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if body["oauth_provider"] != "google" {
			t.Errorf("want google, got %v", body["oauth_provider"])
		}
	})

	t.Run("id is a valid UUID string", func(t *testing.T) {
		t.Parallel()
		_, rc := newMiniRedis(t)
		user := &models.User{ID: uuid.New(), Email: "me@example.com"}
		resp := do(t, buildApp(user, rc, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		idStr, _ := body["id"].(string)
		if _, err := uuid.Parse(idStr); err != nil {
			t.Errorf("id must be a valid UUID, got %q", idStr)
		}
	})
}

// ─── JWKS Handler ─────────────────────────────────────────────────────────────

func TestGetJWKSHandler(t *testing.T) {
	t.Parallel()

	sampleJWKS := &service.JWKS{
		Keys: []service.JWKSKey{
			{Kty: "RSA", Use: "sig", Kid: "kid-abc", Alg: "RS256", N: "bigmod", E: "AQAB"},
		},
	}

	t.Run("success — 200 with JWKS", func(t *testing.T) {
		t.Parallel()
		h := handlers.NewJWKSHandler(&MockJWKSProvider{JWKSResp: sampleJWKS})
		app := newApp(http.MethodGet, "/jwks", h.GetJWKS)
		resp := do(t, app, getReq("/jwks"))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body service.JWKS
		readBody(t, resp, &body)
		if len(body.Keys) != 1 {
			t.Fatalf("want 1 key, got %d", len(body.Keys))
		}
		k := body.Keys[0]
		if k.Kty != "RSA" || k.Use != "sig" || k.Alg != "RS256" {
			t.Errorf("unexpected key fields: %+v", k)
		}
		if k.Kid == "" {
			t.Error("kid must be non-empty")
		}
	})

	t.Run("'keys' array present in response", func(t *testing.T) {
		t.Parallel()
		h := handlers.NewJWKSHandler(&MockJWKSProvider{JWKSResp: &service.JWKS{Keys: []service.JWKSKey{}}})
		resp := do(t, newApp(http.MethodGet, "/jwks", h.GetJWKS), getReq("/jwks"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if _, ok := body["keys"]; !ok {
			t.Error("response must contain 'keys' field")
		}
	})

	t.Run("n and e parameters present", func(t *testing.T) {
		t.Parallel()
		h := handlers.NewJWKSHandler(&MockJWKSProvider{JWKSResp: sampleJWKS})
		resp := do(t, newApp(http.MethodGet, "/jwks", h.GetJWKS), getReq("/jwks"))
		b := rawBody(t, resp)
		if !strings.Contains(string(b), `"n"`) || !strings.Contains(string(b), `"e"`) {
			t.Error("JWKS must contain n and e fields")
		}
	})

	t.Run("serialisation error — 500", func(t *testing.T) {
		t.Parallel()
		h := handlers.NewJWKSHandler(&MockJWKSProvider{JWKSErr: errors.New("key marshal failed")})
		resp := do(t, newApp(http.MethodGet, "/jwks", h.GetJWKS), getReq("/jwks"))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("multiple keys — all returned", func(t *testing.T) {
		t.Parallel()
		multi := &service.JWKS{Keys: []service.JWKSKey{
			{Kty: "RSA", Use: "sig", Kid: "k1", Alg: "RS256"},
			{Kty: "RSA", Use: "sig", Kid: "k2", Alg: "RS256"},
		}}
		h := handlers.NewJWKSHandler(&MockJWKSProvider{JWKSResp: multi})
		resp := do(t, newApp(http.MethodGet, "/jwks", h.GetJWKS), getReq("/jwks"))
		var body service.JWKS
		readBody(t, resp, &body)
		if len(body.Keys) != 2 {
			t.Errorf("want 2 keys, got %d", len(body.Keys))
		}
	})
}

// ─── Error response shape contract ───────────────────────────────────────────

func TestErrorResponseShape(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		setup  func() (*fiber.App, *http.Request)
		wantSt int
		wantE  string
	}{
		{
			name: "register/email_exists",
			setup: func() (*fiber.App, *http.Request) {
				_, rc := newMiniRedis(t)
				h := handlers.NewAuthHandler(&MockAuthService{RegisterErr: errors.New("email already registered")}, rc, 15*time.Minute)
				return newApp("POST", "/r", h.Register),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "password": "pass1234"})
			},
			wantSt: http.StatusConflict, wantE: "email_exists",
		},
		{
			name: "login/unauthorized",
			setup: func() (*fiber.App, *http.Request) {
				_, rc := newMiniRedis(t)
				h := handlers.NewAuthHandler(&MockAuthService{LoginErr: errors.New("invalid email or password")}, rc, 15*time.Minute)
				return newApp("POST", "/r", h.Login),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "password": "pass1234"})
			},
			wantSt: http.StatusUnauthorized, wantE: "unauthorized",
		},
		{
			name: "login/email_not_verified",
			setup: func() (*fiber.App, *http.Request) {
				_, rc := newMiniRedis(t)
				h := handlers.NewAuthHandler(&MockAuthService{
					LoginErr: errors.New("email not verified, please verify your email first"),
				}, rc, 15*time.Minute)
				return newApp("POST", "/r", h.Login),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "password": "pass1234"})
			},
			wantSt: http.StatusForbidden, wantE: "email_not_verified",
		},
		{
			name: "resend/user_not_found",
			setup: func() (*fiber.App, *http.Request) {
				_, rc := newMiniRedis(t)
				h := handlers.NewAuthHandler(&MockAuthService{ResendOTPErr: errors.New("user not found")}, rc, 15*time.Minute)
				return newApp("POST", "/r", h.ResendOTP),
					postJSON(t, "/r", map[string]string{"email": "a@b.com"})
			},
			wantSt: http.StatusNotFound, wantE: "user_not_found",
		},
		{
			name: "verify-otp/too_many_attempts",
			setup: func() (*fiber.App, *http.Request) {
				_, rc := newMiniRedis(t)
				h := handlers.NewAuthHandler(&MockAuthService{
					VerifyOTPErr: errors.New("too many failed attempts, please request a new OTP"),
				}, rc, 15*time.Minute)
				return newApp("POST", "/r", h.VerifyOTP),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "otp": "123456"})
			},
			wantSt: http.StatusTooManyRequests, wantE: "too_many_attempts",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, req := tc.setup()
			resp := do(t, app, req)
			assertStatus(t, tc.wantSt, resp.StatusCode)
			var body map[string]string
			readBody(t, resp, &body)
			if body["error"] != tc.wantE {
				t.Errorf("error: want %q, got %q", tc.wantE, body["error"])
			}
			if body["message"] == "" {
				t.Errorf("message must be non-empty for error %q", tc.wantE)
			}
		})
	}
}

// ─── Adversarial payloads ─────────────────────────────────────────────────────

func TestAdversarialPayloads(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		_, rc := newMiniRedis(t)
		h := handlers.NewAuthHandler(svc, rc, 15*time.Minute)
		return newApp(http.MethodPost, "/register", h.Register)
	}

	t.Run("very long email — service rejects, handler returns 500", func(t *testing.T) {
		t.Parallel()
		app := mk(&MockAuthService{RegisterErr: errors.New("validation failed")})
		resp := do(t, app, postJSON(t, "/register", map[string]string{
			"email": strings.Repeat("a", 300) + "@example.com", "password": "pass1234",
		}))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("unicode email — no panic", func(t *testing.T) {
		t.Parallel()
		app := mk(&MockAuthService{})
		resp := do(t, app, postJSON(t, "/register", map[string]string{
			"email": "用户@例子.com", "password": "pass1234",
		}))
		if resp.StatusCode == 0 {
			t.Fatal("must not panic on unicode email")
		}
	})

	t.Run("SQL injection in email — no panic, service owns sanitisation", func(t *testing.T) {
		t.Parallel()
		app := mk(&MockAuthService{})
		resp := do(t, app, postJSON(t, "/register", map[string]string{
			"email": "'; DROP TABLE users;--@example.com", "password": "pass1234",
		}))
		assertStatus(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("nested object for email field — 400", func(t *testing.T) {
		t.Parallel()
		app := mk(&MockAuthService{})
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(fmt.Sprintf(`{"email":{"inner":"a@b.com"},"password":"%s"}`,
				strings.Repeat("p", 20))))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})
}
