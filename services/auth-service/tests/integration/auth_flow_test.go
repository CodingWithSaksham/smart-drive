package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// testEnv holds everything the tests need, initialised once per suite.
type testEnv struct {
	app     *fiber.App
	db      *gorm.DB
	redis   *redis.Client
	authSvc *service.AuthService
	// jwt, tokens and cfg let signIn mint the token pair a completed Google
	// sign-in ends in; the Google round trip itself cannot run here.
	jwt    *service.JWTService
	tokens *repository.TokenRepository
	cfg    *config.Config
}

// testDBName is the database the integration suite owns. It is separate from the
// smartdrive database the dev stack uses, so a test run never writes dev data.
const testDBName = "smartdrive_test"

// adminURLFrom rewrites a database URL to point at the postgres maintenance
// database, so we can issue CREATE DATABASE from a connection that is not itself
// targeting the database we are about to create.
func adminURLFrom(databaseURL string) (string, error) {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return "", fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	u.Path = "/postgres"
	return u.String(), nil
}

// ensureTestDB creates the test database if it does not already exist. It is
// idempotent, so it is safe on every run and needs no Postgres init script.
// gorm.Open is used directly rather than database.NewPostgresDB because that
// helper runs AutoMigrate, which must not touch the maintenance database.
func ensureTestDB(adminURL string) error {
	db, err := gorm.Open(postgres.Open(adminURL), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return fmt.Errorf("connect to admin database: %w", err)
	}

	// This pool is opened for one statement and no caller keeps a handle on it,
	// so it is closed here rather than handed on. Every newTestEnv opens one,
	// and a pool nobody closes holds its connection open for the life of the
	// test binary.
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("admin database pool: %w", err)
	}
	defer func() { _ = sqlDB.Close() }()

	var exists bool
	if err := db.Raw(
		"SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", testDBName,
	).Scan(&exists).Error; err != nil {
		return fmt.Errorf("check for test database: %w", err)
	}
	if exists {
		return nil
	}

	if err := db.Exec("CREATE DATABASE " + testDBName).Error; err != nil {
		return fmt.Errorf("create test database: %w", err)
	}
	return nil
}

// startPostgres connects to the compose-managed Postgres and returns a migrated
// *gorm.DB.
func startPostgres() (*gorm.DB, error) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return nil, errors.New("DATABASE_URL is not set — run via the auth-test compose service")
	}

	adminURL, err := adminURLFrom(databaseURL)
	if err != nil {
		return nil, err
	}
	if err := ensureTestDB(adminURL); err != nil {
		return nil, err
	}

	// NewPostgresDB runs AutoMigrate(&models.User{}, &models.RefreshToken{}).
	return database.NewPostgresDB(databaseURL)
}

// startRedis connects to the compose-managed Redis. REDIS_URL should point at a
// dedicated logical database (db 1) so newTestEnv's FLUSHDB cannot reach the
// dev auth-service's keys in db 0.
func startRedis() (*redis.Client, error) {
	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		return nil, errors.New("REDIS_URL is not set — run via the auth-test compose service")
	}
	return database.NewRedisClient(redisURL)
}

// newTestEnv connects to the compose-managed Postgres and Redis, resets both to
// a known-empty state, and returns a fully wired Fiber app backed by real
// infrastructure. It trusts no proxy, which is the deployment default.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	return newTestEnvTrusting(t, nil)
}

// newTestEnvTrusting is newTestEnv with the server's TRUSTED_PROXIES set, so
// the limiter's proxy handling can be driven through the app a deployment
// serves rather than through a second app assembled beside it.
func newTestEnvTrusting(t *testing.T, trustedProxies []string) *testEnv {
	t.Helper()

	if testing.Short() {
		t.Skip("integration tests need compose postgres/redis — run: docker compose -p smartdrive -f services/auth-service/docker-compose.yml --profile test run --rm --build auth-test")
	}

	ctx := context.Background()

	db, err := startPostgres()
	if err != nil {
		t.Fatalf("%v", err)
	}
	// The pool is this test's and is released with it. Forty-one tests in this
	// package each open one: left to the process's exit, they together hold
	// more connections than the container's max_connections allows, and the
	// test that asks for the last one gets "sorry, too many clients already".
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("underlying pool: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	redisClient, err := startRedis()
	if err != nil {
		t.Fatalf("%v", err)
	}
	t.Cleanup(func() { redisClient.Close() })

	// Tests share one long-lived Postgres database and one Redis database
	// instead of a pristine container each, so reset both here. Postgres gets
	// TRUNCATE; Redis gets FLUSHDB, which is scoped to the logical database
	// from REDIS_URL (db 1) and so cannot touch the dev auth-service's db 0.
	//
	// Because this reset mutates shared state, top-level tests must NOT call
	// t.Parallel(): a reset that lands after a peer's first write would delete
	// that peer's users and tokens mid-run. Nested subtests are free to run in
	// parallel — they share their parent's env and reset nothing.
	if err := db.Exec("TRUNCATE users, refresh_tokens RESTART IDENTITY CASCADE").Error; err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := redisClient.FlushDB(ctx).Err(); err != nil {
		t.Fatalf("flush redis: %v", err)
	}

	// JWT service, backed by the committed test keypair. Issuer and audience are
	// the configured pair a token must carry to be accepted at all.
	cfg := &config.Config{
		Server: config.ServerConfig{Env: "test", TrustedProxies: trustedProxies},
		App:    config.AppConfig{FrontendURL: "http://localhost:5173"},
		OAuth: config.OAuthConfig{
			GoogleRedirectURL: "http://localhost:8081/v1/oauth/google/callback",
		},
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: 7 * 24 * time.Hour,
			Issuer:             "auth-service",
			Audience:           "smartdrive",
		},
	}

	jwtSvc, err := service.NewJWTService(cfg)
	if err != nil {
		t.Fatalf("init JWT service: %v", err)
	}

	// The service the tests call directly, for the two paths an HTTP request
	// cannot reach: CreateOAuthExchangeCode and ExchangeOAuthCode, whose codes
	// live in Redis rather than in the instance, so this one and the app's are
	// interchangeable.
	userRepo := repository.NewUserRepository(db)
	tokenRepo := repository.NewTokenRepository(db)
	authSvc := service.NewAuthService(userRepo, tokenRepo, jwtSvc, nil, redisClient)

	// The app under test is the service's own, assembled by the constructor
	// cmd/api calls — not a second one built here. The routes, the prefixes and
	// the middleware are therefore the ones a deployment serves, and the /me
	// route answers through the real RequireAuth rather than a copy of it.
	// The production limiter, unsubstituted: ten requests a minute per client
	// address. Every request here arrives from app.Test's one placeholder
	// address, so the helpers clear the counters instead of the ceiling being
	// raised — see clearRateLimits.
	fiberApp, err := app.New(cfg, app.Deps{
		DB:    db,
		Redis: redisClient,
	})
	if err != nil {
		t.Fatalf("assemble the app: %v", err)
	}

	return &testEnv{app: fiberApp, db: db, redis: redisClient, authSvc: authSvc, jwt: jwtSvc, tokens: tokenRepo, cfg: cfg}
}

// requestTimeout caps a single virtual request. The cap turns a wedged request
// into a failure; it does not assert latency. It is generous because a CI
// runner with a handful of vCPUs under -race is slow, and a tripped request
// used to deadlock the whole package (see postRaw).
const requestTimeout = 120 * time.Second

// postRaw is post without the t.Fatalf. A goroutine caller must report the
// error through its own channel instead: t.Fatalf from a non-test goroutine
// runs runtime.Goexit, which would kill the worker before it sent its result
// and leave the collector waiting forever.
//
// The counters are cleared first, and for the same reason get does it: this
// suite is not about the limiter, but the limiter is on these routes.
func postRaw(env *testEnv, path string, body any) (*http.Response, error) {
	if err := clearRateLimits(env.redis); err != nil {
		return nil, fmt.Errorf("clear rate limits: %w", err)
	}

	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	return env.app.Test(req, fiber.TestConfig{Timeout: requestTimeout})
}

func post(t *testing.T, env *testEnv, path string, body any) *http.Response {
	t.Helper()
	resp, err := postRaw(env, path, body)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

// get clears the limiter's counters before the request, as postRaw does: the
// limiter is live on these routes and every request carries the same placeholder
// peer, so a suite that did not clear would answer to it instead of to the
// handler it came to exercise.
func get(t *testing.T, env *testEnv, path, bearerToken string) *http.Response {
	t.Helper()

	if err := clearRateLimits(env.redis); err != nil {
		t.Fatalf("clear rate limits: %v", err)
	}

	req := httptest.NewRequest("GET", path, nil)
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: requestTimeout})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

func decodeJSON(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decode body %q: %v", b, err)
	}
}

func rawJSON(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return string(b)
}

func mustBe(t *testing.T, want, got int) {
	t.Helper()
	if got != want {
		t.Fatalf("status: want %d, got %d", want, got)
	}
}

// createGoogleUser stores a verified account the way GoogleOAuthLogin writes
// one: a provider, an id, and nothing else. The Google round trip itself needs
// Google, so it cannot run here; everything after it is the real thing.
func createGoogleUser(t *testing.T, env *testEnv, email string) *models.User {
	t.Helper()

	provider, oauthID := "google", "google-"+uuid.NewString()
	user := &models.User{
		ID:            uuid.New(),
		Email:         email,
		EmailVerified: true,
		OAuthProvider: &provider,
		OAuthID:       &oauthID,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if err := env.db.Create(user).Error; err != nil {
		t.Fatalf("create user %s: %v", email, err)
	}

	// Reload so the column defaults (role) are on the struct the tokens are
	// minted from, as they are for a user the service reads back.
	var stored models.User
	if err := env.db.First(&stored, "id = ?", user.ID).Error; err != nil {
		t.Fatalf("reload user %s: %v", email, err)
	}
	return &stored
}

// newSession mints the token pair a Google sign-in ends in for user and stores
// the refresh token's row, as AuthService does after the provider says yes.
func newSession(t *testing.T, env *testEnv, user *models.User) models.AuthResponse {
	t.Helper()

	access, err := env.jwt.GenerateAccessToken(user)
	if err != nil {
		t.Fatalf("mint access token: %v", err)
	}
	refresh, err := env.jwt.GenerateRefreshToken(user)
	if err != nil {
		t.Fatalf("mint refresh token: %v", err)
	}
	if err := env.tokens.Create(&models.RefreshToken{
		ID:        uuid.New(),
		UserID:    user.ID,
		TokenHash: utils.HashToken(refresh),
		ExpiresAt: time.Now().Add(env.cfg.JWT.RefreshTokenExpiry),
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("store refresh token: %v", err)
	}

	return models.AuthResponse{
		AccessToken:  access,
		RefreshToken: refresh,
		TokenType:    "Bearer",
		ExpiresIn:    int64(env.cfg.JWT.AccessTokenExpiry.Seconds()),
		User:         user,
	}
}

// signIn is the shared setup: a new Google account and its first session.
func signIn(t *testing.T, env *testEnv, email string) models.AuthResponse {
	t.Helper()
	return newSession(t, env, createGoogleUser(t, env, email))
}

// ─── RefreshToken ─────────────────────────────────────────────────────────────

func TestRefreshToken(t *testing.T) {
	env := newTestEnv(t)

	user := createGoogleUser(t, env, "refresh@example.com")
	first := newSession(t, env, user)

	t.Run("valid refresh token — 200 with new JWT pair", func(t *testing.T) {
		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": first.RefreshToken,
		})
		mustBe(t, http.StatusOK, resp.StatusCode)
		var auth models.AuthResponse
		decodeJSON(t, resp, &auth)
		if auth.AccessToken == "" || auth.RefreshToken == "" {
			t.Fatal("new tokens must be present")
		}
	})

	t.Run("token rotation — old token is revoked in Postgres after refresh", func(t *testing.T) {
		t1 := newSession(t, env, user)

		post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": t1.RefreshToken,
		})

		// Old token's hash must be revoked=true in the DB
		var token models.RefreshToken
		err := env.db.Where("token_hash = ? AND revoked = true", utils.HashToken(t1.RefreshToken)).First(&token).Error
		if err != nil {
			t.Fatal("old token must be marked revoked in DB after rotation")
		}
	})

	t.Run("reuse of rotated token — 401 (real revocation check)", func(t *testing.T) {
		t1 := newSession(t, env, user)

		// First refresh succeeds
		post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": t1.RefreshToken,
		})

		// Second use of the now-rotated token must fail
		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": t1.RefreshToken,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("access token used as refresh token — 401 (wrong type claim)", func(t *testing.T) {
		t1 := newSession(t, env, user)

		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": t1.AccessToken, // deliberately wrong
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("garbage string — 401", func(t *testing.T) {
		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": "this.is.garbage",
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})
}

// ─── Logout ───────────────────────────────────────────────────────────────────

func TestLogout(t *testing.T) {
	env := newTestEnv(t)

	user := createGoogleUser(t, env, "logout@example.com")

	t.Run("valid refresh token — 200 and token revoked in Postgres", func(t *testing.T) {
		auth := newSession(t, env, user)

		resp := post(t, env, "/v1/logout", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		mustBe(t, http.StatusOK, resp.StatusCode)

		// Token must now be revoked in the DB
		var token models.RefreshToken
		env.db.Where("token_hash = ?", utils.HashToken(auth.RefreshToken)).First(&token)
		if !token.Revoked {
			t.Error("token must be revoked in DB after logout")
		}
	})

	t.Run("refresh after logout — 401 (token revoked)", func(t *testing.T) {
		auth := newSession(t, env, user)

		post(t, env, "/v1/logout", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("double logout — 401 (already revoked)", func(t *testing.T) {
		auth := newSession(t, env, user)

		post(t, env, "/v1/logout", map[string]string{"refresh_token": auth.RefreshToken})
		resp := post(t, env, "/v1/logout", map[string]string{"refresh_token": auth.RefreshToken})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})
}

// ─── Protected /me endpoint ───────────────────────────────────────────────────

func TestGetMe(t *testing.T) {
	env := newTestEnv(t)

	const email = "me@example.com"
	auth := signIn(t, env, email)

	t.Run("valid access token — 200 with correct user", func(t *testing.T) {
		resp := get(t, env, "/v1/me", auth.AccessToken)
		mustBe(t, http.StatusOK, resp.StatusCode)
		var user models.User
		decodeJSON(t, resp, &user)
		if user.Email != email {
			t.Errorf("want email=%q, got %q", email, user.Email)
		}
		if !user.EmailVerified {
			t.Error("email_verified must be true")
		}
	})

	t.Run("no token — 401", func(t *testing.T) {
		resp := get(t, env, "/v1/me", "")
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("refresh token used as access token — 401", func(t *testing.T) {
		resp := get(t, env, "/v1/me", auth.RefreshToken)
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("tampered token — 401", func(t *testing.T) {
		parts := strings.Split(auth.AccessToken, ".")
		if len(parts) != 3 {
			t.Skip("access token not a JWT")
		}
		tampered := parts[0] + "." + parts[1] + ".badsig"
		resp := get(t, env, "/v1/me", tampered)
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})
}

// ─── Full session lifecycle ───────────────────────────────────────────────────

func TestCompleteSessionJourney(t *testing.T) {
	env := newTestEnv(t)

	const email = "journey@example.com"

	// 1. Sign in (the Google round trip ends in a token pair)
	user := createGoogleUser(t, env, email)
	firstTokens := newSession(t, env, user)

	// 2. Access protected resource with access token
	r2 := get(t, env, "/v1/me", firstTokens.AccessToken)
	mustBe(t, http.StatusOK, r2.StatusCode)

	// 3. Logout
	r3 := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": firstTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r3.StatusCode)

	// 4. The logged-out session cannot be refreshed
	r4 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": firstTokens.RefreshToken,
	})
	mustBe(t, http.StatusUnauthorized, r4.StatusCode)

	// 5. Sign in again
	secondTokens := newSession(t, env, user)

	// 6. Refresh
	r6 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": secondTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r6.StatusCode)
	var refreshedTokens models.AuthResponse
	decodeJSON(t, r6, &refreshedTokens)

	// 7. Old refresh token is now dead
	r7 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": secondTokens.RefreshToken,
	})
	mustBe(t, http.StatusUnauthorized, r7.StatusCode)

	// 8. Final logout
	r8 := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": refreshedTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r8.StatusCode)

	// 9. Confirm all tokens are dead
	r9 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": refreshedTokens.RefreshToken,
	})
	mustBe(t, http.StatusUnauthorized, r9.StatusCode)
}

// ─── JWKS endpoint ────────────────────────────────────────────────────────────

func TestJWKSEndpoint(t *testing.T) {
	env := newTestEnv(t)

	t.Run("returns valid JWKS with RSA key", func(t *testing.T) {
		req := httptest.NewRequest("GET", "/.well-known/jwks.json", nil)
		resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
		if err != nil {
			t.Fatalf("JWKS request: %v", err)
		}
		mustBe(t, http.StatusOK, resp.StatusCode)

		var jwks service.JWKS
		decodeJSON(t, resp, &jwks)
		if len(jwks.Keys) == 0 {
			t.Fatal("JWKS must contain at least one key")
		}
		key := jwks.Keys[0]
		if key.Kty != "RSA" {
			t.Errorf("kty: want RSA, got %q", key.Kty)
		}
		if key.Alg != "RS256" {
			t.Errorf("alg: want RS256, got %q", key.Alg)
		}
		if key.N == "" || key.E == "" {
			t.Error("key must have n and e parameters")
		}
	})

	t.Run("access token validates against the public key in JWKS", func(t *testing.T) {
		auth := signIn(t, env, fmt.Sprintf("jwks%d@example.com", time.Now().UnixNano()))
		// If we can call /me with the access token and get 200, the JWT
		// was signed with the private key that corresponds to the JWKS public key.
		resp := get(t, env, "/v1/me", auth.AccessToken)
		mustBe(t, http.StatusOK, resp.StatusCode)
	})
}
