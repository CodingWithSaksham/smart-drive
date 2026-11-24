package unit_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
)

type MockAuthService struct {
	mock.Mock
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
	return &models.AuthResponse{
		AccessToken:  "header.payload.sig",
		RefreshToken: "header.refresh.sig",
		TokenType:    "Bearer",
		ExpiresIn:    900,
		User: &models.User{
			ID:            uuid.New(),
			Email:         "user@example.com",
			EmailVerified: true,
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		},
	}
}

// noopCache returns a MockUserCache that silently accepts any Set/Get call.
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

	t.Run("already-revoked token — 401", func(t *testing.T) {
		t.Parallel()
		svc := new(MockAuthService)
		svc.On("Logout", "header.refresh.sig").Return(uuid.Nil, service.ErrRefreshTokenAlreadyRevoked)
		h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
		app := newApp(http.MethodPost, "/logout", h.Logout)
		resp := do(t, app, postJSON(t, "/logout", validBody))
		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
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
		app := newApp(http.MethodGet, "/.well-known/jwks.json", h.GetJWKS)
		resp := do(t, app, getReq("/.well-known/jwks.json"))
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
		resp := do(t, newApp(http.MethodGet, "/.well-known/jwks.json", handlers.NewJWKSHandler(p).GetJWKS), getReq("/.well-known/jwks.json"))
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
		resp := do(t, newApp(http.MethodGet, "/.well-known/jwks.json", handlers.NewJWKSHandler(p).GetJWKS), getReq("/.well-known/jwks.json"))
		b := rawBody(t, resp)
		if !strings.Contains(string(b), `"n"`) || !strings.Contains(string(b), `"e"`) {
			t.Error("JWKS must contain n and e fields")
		}
	})

	t.Run("serialisation error — 500", func(t *testing.T) {
		t.Parallel()
		p := new(MockJWKSProvider)
		p.On("GetJWKS").Return((*service.JWKS)(nil), errors.New("key marshal failed"))
		resp := do(t, newApp(http.MethodGet, "/.well-known/jwks.json", handlers.NewJWKSHandler(p).GetJWKS), getReq("/.well-known/jwks.json"))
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
		resp := do(t, newApp(http.MethodGet, "/.well-known/jwks.json", handlers.NewJWKSHandler(p).GetJWKS), getReq("/.well-known/jwks.json"))
		var body service.JWKS
		readBody(t, resp, &body)
		if len(body.Keys) != 2 {
			t.Errorf("want 2 keys, got %d", len(body.Keys))
		}
	})
}
