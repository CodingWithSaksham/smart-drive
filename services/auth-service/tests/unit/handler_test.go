package unit_test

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

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
)

type MockAuthService struct {
	mock.Mock
}

func (m *MockAuthService) Register(_ context.Context, email, password string) error {
	return m.Called(email, password).Error(0)
}

func (m *MockAuthService) VerifyOTP(_ context.Context, email, otp string) (*models.AuthResponse, error) {
	args := m.Called(email, otp)
	resp, _ := args.Get(0).(*models.AuthResponse)
	return resp, args.Error(1)
}

func (m *MockAuthService) ResendOTP(_ context.Context, email string) error {
	return m.Called(email).Error(0)
}

func (m *MockAuthService) Login(_ context.Context, email, password string) (*models.AuthResponse, error) {
	args := m.Called(email, password)
	resp, _ := args.Get(0).(*models.AuthResponse)
	return resp, args.Error(1)
}

func (m *MockAuthService) RefreshToken(_ context.Context, refreshToken string) (*models.AuthResponse, error) {
	args := m.Called(refreshToken)
	resp, _ := args.Get(0).(*models.AuthResponse)
	return resp, args.Error(1)
}

func (m *MockAuthService) Logout(_ context.Context, refreshToken string) (uuid.UUID, error) {
	args := m.Called(refreshToken)
	id, _ := args.Get(0).(uuid.UUID)
	return id, args.Error(1)
}

func (m *MockAuthService) GoogleOAuthLogin(_ context.Context, code string) (*models.AuthResponse, error) {
	args := m.Called(code)
	resp, _ := args.Get(0).(*models.AuthResponse)
	return resp, args.Error(1)
}

func (m *MockAuthService) CreateOAuthExchangeCode(_ context.Context, resp *models.AuthResponse, binding string) (string, error) {
	args := m.Called(resp, binding)
	return args.String(0), args.Error(1)
}

func (m *MockAuthService) ExchangeOAuthCode(_ context.Context, code, binding string) (*models.AuthResponse, error) {
	args := m.Called(code, binding)
	resp, _ := args.Get(0).(*models.AuthResponse)
	return resp, args.Error(1)
}

var _ interfaces.AuthServiceInterface = (*MockAuthService)(nil)

type MockUserCache struct {
	mock.Mock
}

func (m *MockUserCache) Set(_ context.Context, key string, val []byte, ttl time.Duration) error {
	return m.Called(key, val, ttl).Error(0)
}

func (m *MockUserCache) Get(_ context.Context, key string) ([]byte, error) {
	args := m.Called(key)
	b, _ := args.Get(0).([]byte)
	return b, args.Error(1)
}

func (m *MockUserCache) Del(_ context.Context, key string) error {
	return m.Called(key).Error(0)
}

var _ interfaces.UserCache = (*MockUserCache)(nil)

type MockJWKSProvider struct {
	mock.Mock
}

func (m *MockJWKSProvider) GetJWKS() (*service.JWKS, error) {
	args := m.Called()
	resp, _ := args.Get(0).(*service.JWKS)
	return resp, args.Error(1)
}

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

// noopCache returns a MockUserCache that silently accepts any Set/Get/Del call.
// Use it for tests whose subject is not the cache layer.
func noopCache(t *testing.T) *MockUserCache {
	t.Helper()
	c := new(MockUserCache)
	c.Test(t)
	c.On("Set", mock.Anything, mock.Anything, mock.Anything).Maybe().Return(nil)
	c.On("Get", mock.Anything).Maybe().Return(nil, errors.New("not found"))
	c.On("Del", mock.Anything).Maybe().Return(nil)
	return c
}

func TestRegisterHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		return newApp(http.MethodPost, "/register", h.Register)
	}

	validBody := map[string]string{"email": "new@example.com", "password": "securepass"}

	t.Run("success — 200 with OTP message", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(nil)
		resp := do(t, mk(svc), postJSON(t, "/register", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if !strings.Contains(body["message"], "OTP sent") {
			t.Errorf("unexpected message: %q", body["message"])
		}
	})

	t.Run("duplicate email — 409 email_exists", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(errors.New("email already registered"))
		resp := do(t, mk(svc), postJSON(t, "/register", validBody))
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
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(errors.New("db timeout"))
		resp := do(t, mk(svc), postJSON(t, "/register", validBody))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("service refuses the input — 400 validation_error", func(t *testing.T) {
		t.Parallel()
		// The refusal is the one the real validator produces, so the text
		// asserted below moves with the validator rather than being a copy of
		// it that can outlive it — which is what a hard-coded string was.
		refusal := utils.ValidatePassword(strings.Repeat("a", 73))
		if refusal == nil {
			t.Fatal("the validator does not refuse a 73-byte password, so this test has no refusal to pass through")
		}

		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(refusal)
		resp := do(t, mk(svc), postJSON(t, "/register", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "validation_error" {
			t.Errorf("want validation_error, got %q", body["error"])
		}
		if body["message"] != refusal.Error() {
			t.Errorf("message = %q, want the validator's own text %q", body["message"], refusal.Error())
		}
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("JSON array instead of object — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader(`["email","password"]`))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("numeric values for string fields — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`{"email":12345,"password":99999}`))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("text/plain with valid JSON — Fiber parses it (200)", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(nil)
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`{"email":"a@b.com","password":"pass1234"}`))
		req.Header.Set("Content-Type", "text/plain")
		assertStatus(t, http.StatusOK, do(t, mk(svc), req).StatusCode)
	})

	t.Run("text/plain with malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register", strings.NewReader("not json"))
		req.Header.Set("Content-Type", "text/plain")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("extra unknown fields ignored — 200", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(nil)
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(`{"email":"a@b.com","password":"pass1234","admin":true}`))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusOK, do(t, mk(svc), req).StatusCode)
	})
}

// ─── VerifyOTP ─────────────────────────────────────────────────────────────────

func TestVerifyOTPHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService, cache *MockUserCache) *fiber.App {
		h := handlers.NewAuthHandler(svc, cache, 15*time.Minute)
		return newApp(http.MethodPost, "/verify-otp", h.VerifyOTP)
	}

	validBody := map[string]string{"email": "user@example.com", "otp": "123456"}

	t.Run("success — 200 with AuthResponse", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		resp := do(t, mk(svc, cache), postJSON(t, "/verify-otp", validBody))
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

	t.Run("success — user profile is cached after verification", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Set", "user_profile:"+auth.User.ID.String(), mock.Anything, 15*time.Minute).Return(nil).Once()

		do(t, mk(svc, cache), postJSON(t, "/verify-otp", validBody))

		cache.AssertExpectations(t)
	})

	t.Run("success — cached profile TTL equals userCacheTTL", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		const ttl = 15 * time.Minute
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Set", mock.Anything, mock.Anything, ttl).Return(nil).Once()

		h := handlers.NewAuthHandler(svc, cache, ttl)
		app := newApp(http.MethodPost, "/verify-otp", h.VerifyOTP)
		do(t, app, postJSON(t, "/verify-otp", validBody))

		cache.AssertExpectations(t)
	})

	t.Run("success — password hash absent from HTTP response", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		resp := do(t, mk(svc, cache), postJSON(t, "/verify-otp", validBody))
		b := rawBody(t, resp)
		if strings.Contains(string(b), "bcrypt_hash") {
			t.Errorf("password hash value must not appear: %s", b)
		}
	})

	t.Run("invalid OTP — 400 invalid_otp", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("invalid OTP"))
		cache := new(MockUserCache)
		cache.Test(t)

		resp := do(t, mk(svc, cache), postJSON(t, "/verify-otp", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "invalid_otp" {
			t.Errorf("want invalid_otp, got %q", body["error"])
		}
	})

	t.Run("OTP expired or not found — 400 invalid_otp", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("OTP expired or not found"))
		assertStatus(t, http.StatusBadRequest, do(t, mk(svc, new(MockUserCache)), postJSON(t, "/verify-otp", validBody)).StatusCode)
	})

	t.Run("too many attempts — 429 too_many_attempts", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("too many failed attempts, please request a new OTP"))
		cache := new(MockUserCache)
		cache.Test(t)

		resp := do(t, mk(svc, cache), postJSON(t, "/verify-otp", validBody))
		assertStatus(t, http.StatusTooManyRequests, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "too_many_attempts" {
			t.Errorf("want too_many_attempts, got %q", body["error"])
		}
	})

	t.Run("service error — 500 and nothing cached", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("VerifyOTP", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("redis timeout"))
		cache := new(MockUserCache)
		cache.Test(t)

		do(t, mk(svc, cache), postJSON(t, "/verify-otp", validBody))

		cache.AssertNumberOfCalls(t, "Set", 0)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/verify-otp", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService), new(MockUserCache)), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/verify-otp", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService), new(MockUserCache)), req).StatusCode)
	})
}

// ─── ResendOTP ─────────────────────────────────────────────────────────────────

func TestResendOTPHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		return newApp(http.MethodPost, "/resend-otp", h.ResendOTP)
	}

	validBody := map[string]string{"email": "user@example.com"}

	t.Run("success — 200", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("ResendOTP", mock.Anything).Return(nil)
		resp := do(t, mk(svc), postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if !strings.Contains(body["message"], "OTP resent") {
			t.Errorf("unexpected message: %q", body["message"])
		}
	})

	t.Run("user not found — 404 user_not_found", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("ResendOTP", mock.Anything).Return(errors.New("user not found"))
		resp := do(t, mk(svc), postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusNotFound, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "user_not_found" {
			t.Errorf("want user_not_found, got %q", body["error"])
		}
	})

	t.Run("already verified — 400 already_verified", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("ResendOTP", mock.Anything).Return(errors.New("email already verified"))
		resp := do(t, mk(svc), postJSON(t, "/resend-otp", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "already_verified" {
			t.Errorf("want already_verified, got %q", body["error"])
		}
	})

	t.Run("SMTP failure — 500", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("ResendOTP", mock.Anything).Return(errors.New("smtp dial timeout"))
		assertStatus(t, http.StatusInternalServerError, do(t, mk(svc), postJSON(t, "/resend-otp", validBody)).StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/resend-otp", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/resend-otp", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})
}

// ─── Login ────────────────────────────────────────────────────────────────────

func TestLoginHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService, cache *MockUserCache) *fiber.App {
		h := handlers.NewAuthHandler(svc, cache, 15*time.Minute)
		return newApp(http.MethodPost, "/login", h.Login)
	}

	validBody := map[string]string{"email": "user@example.com", "password": "securepass"}

	t.Run("success — 200 with tokens and user", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		resp := do(t, mk(svc, cache), postJSON(t, "/login", validBody))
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
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Set", "user_profile:"+auth.User.ID.String(), mock.Anything, 15*time.Minute).Return(nil).Once()

		do(t, mk(svc, cache), postJSON(t, "/login", validBody))

		cache.AssertExpectations(t)
	})

	t.Run("success — password hash absent from response", func(t *testing.T) {
		t.Parallel()
		auth := sampleAuthResp()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return(auth, nil)
		cache := new(MockUserCache)
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)

		resp := do(t, mk(svc, cache), postJSON(t, "/login", validBody))
		b := rawBody(t, resp)
		if strings.Contains(string(b), "bcrypt_hash") {
			t.Errorf("password hash must not appear: %s", b)
		}
	})

	t.Run("wrong credentials — 401 unauthorized", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("invalid email or password"))
		cache := new(MockUserCache)
		cache.Test(t)

		resp := do(t, mk(svc, cache), postJSON(t, "/login", validBody))
		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "unauthorized" {
			t.Errorf("want unauthorized, got %q", body["error"])
		}
	})

	t.Run("wrong credentials — response does not reveal whether email exists", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("invalid email or password"))
		cache := new(MockUserCache)
		cache.Test(t)

		resp := do(t, mk(svc, cache), postJSON(t, "/login", validBody))
		b := rawBody(t, resp)
		if strings.Contains(strings.ToLower(string(b)), "not found") {
			t.Errorf("must not leak user existence: %s", b)
		}
	})

	t.Run("service refuses the input — 400 validation_error", func(t *testing.T) {
		t.Parallel()
		// Obtained from the validator rather than written out, so the text this
		// test asserts is one the validator actually produces.
		refusal := utils.ValidatePassword(strings.Repeat("a", 73))
		if refusal == nil {
			t.Fatal("the validator does not refuse a 73-byte password, so this test has no refusal to pass through")
		}

		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), refusal)
		cache := new(MockUserCache)
		cache.Test(t)

		resp := do(t, mk(svc, cache), postJSON(t, "/login", validBody))
		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "validation_error" {
			t.Errorf("want validation_error, got %q", body["error"])
		}
		if body["message"] != refusal.Error() {
			t.Errorf("message = %q, want the validator's own text %q", body["message"], refusal.Error())
		}
	})

	t.Run("email not verified — 403 email_not_verified", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("email not verified, please verify your email first"))
		cache := new(MockUserCache)
		cache.Test(t)

		resp := do(t, mk(svc, cache), postJSON(t, "/login", validBody))
		assertStatus(t, http.StatusForbidden, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if body["error"] != "email_not_verified" {
			t.Errorf("want email_not_verified, got %q", body["error"])
		}
	})

	t.Run("failed login — nothing cached in Redis", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("invalid email or password"))
		cache := new(MockUserCache)
		cache.Test(t)

		do(t, mk(svc, cache), postJSON(t, "/login", validBody))

		cache.AssertNumberOfCalls(t, "Set", 0)
	})

	t.Run("internal service error — 500", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("db query timeout"))
		assertStatus(t, http.StatusInternalServerError,
			do(t, mk(svc, new(MockUserCache)), postJSON(t, "/login", validBody)).StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/login", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService), new(MockUserCache)), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/login", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService), new(MockUserCache)), req).StatusCode)
	})
}

// ─── RefreshToken ─────────────────────────────────────────────────────────────

func TestRefreshTokenHandler(t *testing.T) {
	t.Parallel()

	mk := func(svc *MockAuthService) *fiber.App {
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		return newApp(http.MethodPost, "/refresh", h.RefreshToken)
	}

	validBody := map[string]string{"refresh_token": "header.refresh.sig"}

	t.Run("success — 200 with new token pair", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("RefreshToken", mock.Anything).Return(sampleAuthResp(), nil)
		resp := do(t, mk(svc), postJSON(t, "/refresh", validBody))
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
			svc := new(MockAuthService)
			svc.On("RefreshToken", mock.Anything).Return((*models.AuthResponse)(nil), errors.New(tc.msg))
			resp := do(t, mk(svc), postJSON(t, "/refresh", validBody))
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
		svc := new(MockAuthService)
		svc.On("RefreshToken", mock.Anything).Return((*models.AuthResponse)(nil), errors.New("invalid refresh token"))
		resp := do(t, mk(svc), postJSON(t, "/refresh", map[string]string{"refresh_token": ""}))
		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/refresh", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/refresh", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})
}

// ─── Logout ───────────────────────────────────────────────────────────────────

func TestLogoutHandler(t *testing.T) {
	t.Parallel()

	validBody := map[string]string{"refresh_token": "header.refresh.sig"}

	t.Run("success — 200 with logged-out message", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(uuid.New(), nil)
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		resp := do(t, app, postJSON(t, "/logout", validBody))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body map[string]string
		readBody(t, resp, &body)
		if !strings.Contains(body["message"], "Logged out") {
			t.Errorf("unexpected message: %q", body["message"])
		}
	})

	// The regression this task exists for. /logout is not behind RequireAuth —
	// a client whose access token has expired must still be able to log out —
	// so nothing populates Locals on the route, and the handler's old
	// c.Locals("userID") branch could never fire: the cached profile stayed in
	// Redis until its TTL. The identity has to come from the refresh token the
	// request carries, which the service reads and hands back.
	t.Run("evicts the cached profile of the token's user", func(t *testing.T) {
		t.Parallel()
		userID := uuid.New()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(userID, nil)
		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Del", "user_profile:"+userID.String()).Return(nil).Once()

		h := handlers.NewAuthHandler(svc, cache, 15*time.Minute)
		resp := do(t, newApp(http.MethodPost, "/logout", h.Logout), postJSON(t, "/logout", validBody))

		assertStatus(t, http.StatusOK, resp.StatusCode)
		cache.AssertExpectations(t)
	})

	// uuid.Nil is what the service returns for a token it revoked but could read
	// no subject from. There is no key to delete, and the logout still succeeds
	// — the token is dead either way.
	t.Run("token with no readable subject — cache untouched, still 200", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(uuid.Nil, nil)
		cache := new(MockUserCache)
		cache.Test(t)

		h := handlers.NewAuthHandler(svc, cache, 15*time.Minute)
		resp := do(t, newApp(http.MethodPost, "/logout", h.Logout), postJSON(t, "/logout", validBody))

		assertStatus(t, http.StatusOK, resp.StatusCode)
		cache.AssertNumberOfCalls(t, "Del", 0)
	})

	// A failed revoke must not evict: the profile may belong to a session that
	// is still live (a logout with an already-revoked token says nothing about
	// the pair a later login minted).
	t.Run("already-revoked token — 401 and no eviction", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(uuid.New(), service.ErrRefreshTokenAlreadyRevoked)
		cache := new(MockUserCache)
		cache.Test(t)

		h := handlers.NewAuthHandler(svc, cache, 15*time.Minute)
		resp := do(t, newApp(http.MethodPost, "/logout", h.Logout), postJSON(t, "/logout", validBody))

		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
		cache.AssertNumberOfCalls(t, "Del", 0)
	})

	t.Run("service error — 500", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(uuid.Nil, errors.New("db error"))
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		assertStatus(t, http.StatusInternalServerError, do(t, app, postJSON(t, "/logout", validBody)).StatusCode)
	})

	// NewAuthHandler documents that a nil cache disables profile caching.
	// Logout is the one route that reaches the cache on its success path, so
	// this is where the disabled cache has to be survivable: without the nil
	// guard the delete panics and a successful logout answers 500.
	t.Run("cache disabled (nil) — logout still 200", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(uuid.New(), nil)
		h := handlers.NewAuthHandler(svc, nil, 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		assertStatus(t, http.StatusOK, do(t, app, postJSON(t, "/logout", validBody)).StatusCode)
	})

	t.Run("malformed JSON — 400", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		req := httptest.NewRequest("POST", "/logout", strings.NewReader("{bad"))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})

	t.Run("empty body — 400", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		req := httptest.NewRequest("POST", "/logout", strings.NewReader(""))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, app, req).StatusCode)
	})
}

// ─── GetMe ────────────────────────────────────────────────────────────────────

func TestGetMeHandler(t *testing.T) {
	t.Parallel()

	buildApp := func(user *models.User, cache interfaces.UserCache, ttl time.Duration) *fiber.App {
		h := handlers.NewAuthHandler(new(MockAuthService), cache, ttl)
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
		user := &models.User{ID: uuid.New(), Email: "me@example.com", EmailVerified: true}
		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Get", "user_profile:"+user.ID.String()).Return(nil, errors.New("not found"))
		cache.On("Set", "user_profile:"+user.ID.String(), mock.Anything, 15*time.Minute).Return(nil).Once()

		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)

		var body models.User
		readBody(t, resp, &body)
		if body.Email != "me@example.com" {
			t.Errorf("want email=me@example.com, got %q", body.Email)
		}
		cache.AssertExpectations(t)
	})

	t.Run("cache hit — serves user from cache, not Locals", func(t *testing.T) {
		t.Parallel()
		userID := uuid.New()
		cachedUser := &models.User{ID: userID, Email: "from-cache@example.com", EmailVerified: true}
		cachedJSON, _ := json.Marshal(cachedUser)

		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Get", "user_profile:"+userID.String()).Return(cachedJSON, nil)

		localsUser := &models.User{ID: userID, Email: "from-db@example.com"}
		resp := do(t, buildApp(localsUser, cache, 15*time.Minute), getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)

		var body models.User
		readBody(t, resp, &body)
		if body.Email != "from-cache@example.com" {
			t.Errorf("want from-cache@example.com (cache hit), got %q", body.Email)
		}
		cache.AssertNumberOfCalls(t, "Set", 0)
	})

	t.Run("cache disabled (nil) — serves from Locals", func(t *testing.T) {
		t.Parallel()
		user := &models.User{ID: uuid.New(), Email: "me@example.com", EmailVerified: true}
		resp := do(t, buildApp(user, nil, 0), getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		var body models.User
		readBody(t, resp, &body)
		if body.Email != "me@example.com" {
			t.Errorf("want me@example.com, got %q", body.Email)
		}
	})

	// A stored value that is not a user — a truncated write, a key from another
	// version of the struct — has to read as a miss. Without the Unmarshal
	// check the handler would serve a zero-value user with a 200, which is
	// worse than the cache fault: the caller cannot tell it apart from a real
	// profile.
	t.Run("corrupt cache entry — treated as a miss, serves from Locals", func(t *testing.T) {
		t.Parallel()
		user := &models.User{ID: uuid.New(), Email: "from-db@example.com", EmailVerified: true}
		cache := new(MockUserCache)
		cache.Test(t)
		cache.On("Get", "user_profile:"+user.ID.String()).Return([]byte("{not a user"), nil)
		cache.On("Set", "user_profile:"+user.ID.String(), mock.Anything, 15*time.Minute).Return(nil).Once()

		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
		assertStatus(t, http.StatusOK, resp.StatusCode)

		var body models.User
		readBody(t, resp, &body)
		if body.Email != "from-db@example.com" {
			t.Errorf("want the Locals user, got %q", body.Email)
		}
		cache.AssertExpectations(t)
	})

	t.Run("no user in Locals — panic caught by recover → 500", func(t *testing.T) {
		t.Parallel()
		resp := do(t, buildApp(nil, noopCache(t), 15*time.Minute), getReq("/me"))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("password hash absent from response", func(t *testing.T) {
		t.Parallel()
		pw := "should_not_appear"
		user := &models.User{ID: uuid.New(), Email: "me@example.com", PasswordHash: &pw}
		cache := new(MockUserCache)
		cache.On("Get", mock.Anything).Return(nil, errors.New("not found"))
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
		b := rawBody(t, resp)
		if strings.Contains(string(b), "should_not_appear") {
			t.Errorf("password hash must not appear: %s", b)
		}
	})

	t.Run("email_verified field present and correct", func(t *testing.T) {
		t.Parallel()
		user := &models.User{ID: uuid.New(), Email: "me@example.com", EmailVerified: true}
		cache := new(MockUserCache)
		cache.On("Get", mock.Anything).Return(nil, errors.New("not found"))
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if body["email_verified"] != true {
			t.Errorf("email_verified: want true, got %v", body["email_verified"])
		}
	})

	t.Run("oauth_provider omitted when nil", func(t *testing.T) {
		t.Parallel()
		user := &models.User{ID: uuid.New(), Email: "me@example.com", OAuthProvider: nil}
		cache := new(MockUserCache)
		cache.On("Get", mock.Anything).Return(nil, errors.New("not found"))
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if _, ok := body["oauth_provider"]; ok {
			t.Error("oauth_provider must be omitted when nil")
		}
	})

	t.Run("oauth_provider present when set", func(t *testing.T) {
		t.Parallel()
		p := "google"
		user := &models.User{ID: uuid.New(), Email: "me@example.com", OAuthProvider: &p}
		cache := new(MockUserCache)
		cache.On("Get", mock.Anything).Return(nil, errors.New("not found"))
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if body["oauth_provider"] != "google" {
			t.Errorf("want google, got %v", body["oauth_provider"])
		}
	})

	t.Run("id is a valid UUID string", func(t *testing.T) {
		t.Parallel()
		user := &models.User{ID: uuid.New(), Email: "me@example.com"}
		cache := new(MockUserCache)
		cache.On("Get", mock.Anything).Return(nil, errors.New("not found"))
		cache.On("Set", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		resp := do(t, buildApp(user, cache, 15*time.Minute), getReq("/me"))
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
		p := new(MockJWKSProvider)
		p.On("GetJWKS").Return(sampleJWKS, nil)
		h := handlers.NewJWKSHandler(p)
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
		p := new(MockJWKSProvider)
		p.On("GetJWKS").Return(&service.JWKS{Keys: []service.JWKSKey{}}, nil)
		resp := do(t, newApp(http.MethodGet, "/jwks", handlers.NewJWKSHandler(p).GetJWKS), getReq("/jwks"))
		var body map[string]interface{}
		readBody(t, resp, &body)
		if _, ok := body["keys"]; !ok {
			t.Error("response must contain 'keys' field")
		}
	})

	t.Run("n and e parameters present", func(t *testing.T) {
		t.Parallel()
		p := new(MockJWKSProvider)
		p.On("GetJWKS").Return(sampleJWKS, nil)
		resp := do(t, newApp(http.MethodGet, "/jwks", handlers.NewJWKSHandler(p).GetJWKS), getReq("/jwks"))
		b := rawBody(t, resp)
		if !strings.Contains(string(b), `"n"`) || !strings.Contains(string(b), `"e"`) {
			t.Error("JWKS must contain n and e fields")
		}
	})

	t.Run("serialisation error — 500", func(t *testing.T) {
		t.Parallel()
		p := new(MockJWKSProvider)
		p.On("GetJWKS").Return((*service.JWKS)(nil), errors.New("key marshal failed"))
		resp := do(t, newApp(http.MethodGet, "/jwks", handlers.NewJWKSHandler(p).GetJWKS), getReq("/jwks"))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("multiple keys — all returned", func(t *testing.T) {
		t.Parallel()
		multi := &service.JWKS{Keys: []service.JWKSKey{
			{Kty: "RSA", Use: "sig", Kid: "k1", Alg: "RS256"},
			{Kty: "RSA", Use: "sig", Kid: "k2", Alg: "RS256"},
		}}
		p := new(MockJWKSProvider)
		p.On("GetJWKS").Return(multi, nil)
		resp := do(t, newApp(http.MethodGet, "/jwks", handlers.NewJWKSHandler(p).GetJWKS), getReq("/jwks"))
		var body service.JWKS
		readBody(t, resp, &body)
		if len(body.Keys) != 2 {
			t.Errorf("want 2 keys, got %d", len(body.Keys))
		}
	})
}

// TestJWKSIsServedOnBothPaths pins the alias. event-service is configured with
// JWKS_URL=http://auth-service:8081/jwks and its fetcher refuses redirects, so a
// path that 404s or answers with one caches no key and turns every request it
// fronts into a 503. Both paths therefore have to answer the same document in a
// single 200: the alias is a second route to the same handler, not a link to
// the discovery path.
//
// Unlike the tests above, this one runs the real JWT service rather than the
// stub, so what is compared is the document the service actually publishes.
func TestJWKSIsServedOnBothPaths(t *testing.T) {
	t.Parallel()

	jwksHandler := handlers.NewJWKSHandler(setupJWTService(t))

	// Routed as cmd/api/main.go routes them.
	discovery := newApp(http.MethodGet, "/.well-known/jwks.json", jwksHandler.GetJWKS)
	alias := newApp(http.MethodGet, "/jwks", jwksHandler.GetJWKS)

	serve := func(app *fiber.App, path string) []byte {
		t.Helper()
		resp := do(t, app, getReq(path))
		assertStatus(t, http.StatusOK, resp.StatusCode)
		return rawBody(t, resp)
	}

	body := serve(discovery, "/.well-known/jwks.json")
	if got := serve(alias, "/jwks"); !bytes.Equal(got, body) {
		t.Errorf("/jwks served %s, /.well-known/jwks.json served %s — one handler, one document", got, body)
	}

	var jwks service.JWKS
	if err := json.Unmarshal(body, &jwks); err != nil {
		t.Fatalf("unmarshal %q: %v", body, err)
	}
	if len(jwks.Keys) != 1 || jwks.Keys[0].Kid == "" {
		t.Errorf("the published document is not the single signed key: %s", body)
	}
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
				svc := new(MockAuthService)
				svc.On("Register", mock.Anything, mock.Anything).Return(errors.New("email already registered"))
				h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
				return newApp("POST", "/r", h.Register),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "password": "pass1234"})
			},
			wantSt: http.StatusConflict, wantE: "email_exists",
		},
		{
			name: "login/unauthorized",
			setup: func() (*fiber.App, *http.Request) {
				svc := new(MockAuthService)
				svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("invalid email or password"))
				h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
				return newApp("POST", "/r", h.Login),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "password": "pass1234"})
			},
			wantSt: http.StatusUnauthorized, wantE: "unauthorized",
		},
		{
			name: "login/email_not_verified",
			setup: func() (*fiber.App, *http.Request) {
				svc := new(MockAuthService)
				svc.On("Login", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("email not verified, please verify your email first"))
				h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
				return newApp("POST", "/r", h.Login),
					postJSON(t, "/r", map[string]string{"email": "a@b.com", "password": "pass1234"})
			},
			wantSt: http.StatusForbidden, wantE: "email_not_verified",
		},
		{
			name: "resend/user_not_found",
			setup: func() (*fiber.App, *http.Request) {
				svc := new(MockAuthService)
				svc.On("ResendOTP", mock.Anything).Return(errors.New("user not found"))
				h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
				return newApp("POST", "/r", h.ResendOTP),
					postJSON(t, "/r", map[string]string{"email": "a@b.com"})
			},
			wantSt: http.StatusNotFound, wantE: "user_not_found",
		},
		{
			name: "verify-otp/too_many_attempts",
			setup: func() (*fiber.App, *http.Request) {
				svc := new(MockAuthService)
				svc.On("VerifyOTP", mock.Anything, mock.Anything).Return((*models.AuthResponse)(nil), errors.New("too many failed attempts, please request a new OTP"))
				h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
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
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		return newApp(http.MethodPost, "/register", h.Register)
	}

	t.Run("very long email — service rejects, handler returns 500", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(errors.New("validation failed"))
		resp := do(t, mk(svc), postJSON(t, "/register", map[string]string{
			"email": strings.Repeat("a", 300) + "@example.com", "password": "pass1234",
		}))
		assertStatus(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("unicode email — no panic", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(nil)
		resp := do(t, mk(svc), postJSON(t, "/register", map[string]string{
			"email": "用户@例子.com", "password": "pass1234",
		}))
		if resp.StatusCode == 0 {
			t.Fatal("must not panic on unicode email")
		}
	})

	t.Run("SQL injection in email — no panic, service owns sanitisation", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Register", mock.Anything, mock.Anything).Return(nil)
		resp := do(t, mk(svc), postJSON(t, "/register", map[string]string{
			"email": "'; DROP TABLE users;--@example.com", "password": "pass1234",
		}))
		assertStatus(t, http.StatusOK, resp.StatusCode)
	})

	t.Run("nested object for email field — 400", func(t *testing.T) {
		t.Parallel()
		req := httptest.NewRequest("POST", "/register",
			strings.NewReader(fmt.Sprintf(`{"email":{"inner":"a@b.com"},"password":"%s"}`,
				strings.Repeat("p", 20))))
		req.Header.Set("Content-Type", "application/json")
		assertStatus(t, http.StatusBadRequest, do(t, mk(new(MockAuthService)), req).StatusCode)
	})
}
