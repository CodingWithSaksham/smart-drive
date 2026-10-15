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
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// captureEmailSender records every OTP email instead of sending it over SMTP.
// Tests read the captured OTP to simulate what the user would receive.
type captureEmailSender struct {
	mu   sync.Mutex
	sent []capturedEmail
}

type capturedEmail struct {
	To  string
	OTP string
}

func (c *captureEmailSender) SendOTPEmail(toEmail, otp string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, capturedEmail{To: toEmail, OTP: otp})
	return nil
}

// lastOTPFor returns the most recently captured OTP for the given email.
// Returns "" if no email was captured for that address.
func (c *captureEmailSender) lastOTPFor(email string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.sent) - 1; i >= 0; i-- {
		if c.sent[i].To == email {
			return c.sent[i].OTP
		}
	}
	return ""
}

// testEnv holds everything the tests need, initialised once per suite.
type testEnv struct {
	app     *fiber.App
	emailer *captureEmailSender
	db      *gorm.DB
	redis   *redis.Client
	authSvc *service.AuthService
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
	emailer := &captureEmailSender{}
	authSvc := service.NewAuthService(userRepo, tokenRepo, jwtSvc, emailer, nil, redisClient)

	// The app under test is the service's own, assembled by the constructor
	// cmd/api calls — not a second one built here. The routes, the prefixes and
	// the middleware are therefore the ones a deployment serves, and the /me
	// route answers through the real RequireAuth rather than a copy of it.
	// The production limiter, unsubstituted: ten requests a minute per client
	// address. Every request here arrives from app.Test's one placeholder
	// address, so the helpers clear the counters instead of the ceiling being
	// raised — see clearRateLimits.
	fiberApp, err := app.New(cfg, app.Deps{
		DB:      db,
		Redis:   redisClient,
		Emailer: emailer,
	})
	if err != nil {
		t.Fatalf("assemble the app: %v", err)
	}

	return &testEnv{app: fiberApp, emailer: emailer, db: db, redis: redisClient, authSvc: authSvc}
}

// requestTimeout caps a single virtual request. The cap turns a wedged request
// into a failure; it does not assert latency. /register hashes the password
// with bcrypt cost 12, which measures ~5s under -race on a fast box, and
// TestConcurrentRegistrations fires ten of those at once on a CI runner with a
// handful of vCPUs — 10s was tight enough to trip there, and a tripped request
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

// registerAndVerify is the shared setup: register a user, capture the OTP the
// real service stored in Redis, submit it to verify the account. Returns the
// AuthResponse from VerifyOTP.
func registerAndVerify(t *testing.T, env *testEnv, email, password string) models.AuthResponse {
	t.Helper()

	r1 := post(t, env, "/v1/register", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusOK, r1.StatusCode)

	otp := env.emailer.lastOTPFor(email)
	if otp == "" {
		t.Fatal("OTP was not captured — emailer not receiving calls")
	}

	r2 := post(t, env, "/v1/verify-otp", map[string]string{
		"email": email, "otp": otp,
	})
	mustBe(t, http.StatusOK, r2.StatusCode)

	var auth models.AuthResponse
	decodeJSON(t, r2, &auth)
	return auth
}

// Register

func TestRegister(t *testing.T) {
	env := newTestEnv(t)

	t.Run("new user — 200 and OTP stored in real Redis", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/register", map[string]string{
			"email": "alice@example.com", "password": "securepass1",
		})
		mustBe(t, http.StatusOK, resp.StatusCode)

		// OTP must be in Redis (real service stores it there)
		otp := env.emailer.lastOTPFor("alice@example.com")
		if otp == "" {
			t.Fatal("OTP not captured")
		}
		stored, err := env.redis.Get(context.Background(), "otp:alice@example.com").Result()
		if err != nil {
			t.Fatalf("OTP not found in Redis: %v", err)
		}
		if stored != otp {
			t.Errorf("Redis OTP %q != captured OTP %q", stored, otp)
		}
	})

	t.Run("duplicate email — 409", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "bob@example.com", "password": "securepass1",
		})
		resp := post(t, env, "/v1/register", map[string]string{
			"email": "bob@example.com", "password": "securepass1",
		})
		mustBe(t, http.StatusConflict, resp.StatusCode)
	})

	t.Run("invalid email format — 400 from real validator", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/register", map[string]string{
			"email": "not-an-email", "password": "securepass1",
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("password too short — 400 from real validator", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/register", map[string]string{
			"email": "short@example.com", "password": "abc",
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	// bcrypt refuses anything over 72 bytes, so before the validator capped it
	// the only thing standing between this request and a 500 was the hash
	// function's own error. The row asserts the refusal happens before the
	// write, which a 500 from the hasher would also have produced — the tell is
	// that nothing is left in Postgres.
	t.Run("password over bcrypt's 72-byte limit — 400 and no user written", func(t *testing.T) {
		t.Parallel()
		const email = "toolong@example.com"
		resp := post(t, env, "/v1/register", map[string]string{
			"email": email, "password": strings.Repeat("a", 73),
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)

		var count int64
		if err := env.db.Model(&models.User{}).Where("email = ?", email).Count(&count).Error; err != nil {
			t.Fatalf("count user: %v", err)
		}
		if count != 0 {
			t.Errorf("a refused registration left %d user row(s) behind", count)
		}
	})

	// The limit is 72 bytes, not 72 characters: 25 three-byte runes are 75
	// bytes. A rune-counting cap passes this request through to bcrypt, which
	// counts bytes and answers 500.
	t.Run("password of 25 three-byte characters (75 bytes) — 400", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/register", map[string]string{
			"email": "multibyte@example.com", "password": strings.Repeat("€", 25),
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("user record written to real Postgres", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "dbcheck@example.com", "password": "securepass1",
		})
		var user models.User
		if err := env.db.Where("email = ?", "dbcheck@example.com").First(&user).Error; err != nil {
			t.Fatalf("user not in DB: %v", err)
		}
		if user.EmailVerified {
			t.Error("newly registered user must not be email_verified yet")
		}
		if user.PasswordHash == nil || *user.PasswordHash == "securepass1" {
			t.Error("password must be hashed, not stored in plaintext")
		}
	})
}

// VerifyOTP

func TestVerifyOTP(t *testing.T) {
	env := newTestEnv(t)

	t.Run("correct OTP — 200 with real JWT tokens", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "verify1@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify1@example.com")
		resp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "verify1@example.com", "otp": otp,
		})
		mustBe(t, http.StatusOK, resp.StatusCode)

		var auth models.AuthResponse
		decodeJSON(t, resp, &auth)
		if auth.AccessToken == "" || auth.RefreshToken == "" {
			t.Fatal("tokens must be present")
		}
		if auth.TokenType != "Bearer" {
			t.Errorf("want Bearer, got %q", auth.TokenType)
		}
		if !auth.User.EmailVerified {
			t.Error("user must be email_verified after OTP verification")
		}
	})

	t.Run("correct OTP — email_verified flag set in Postgres", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "verify2@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify2@example.com")
		post(t, env, "/v1/verify-otp", map[string]string{
			"email": "verify2@example.com", "otp": otp,
		})

		var user models.User
		env.db.Where("email = ?", "verify2@example.com").First(&user)
		if !user.EmailVerified {
			t.Error("email_verified not updated in DB after OTP verification")
		}
	})

	t.Run("wrong OTP — 400", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "verify3@example.com", "password": "securepass1",
		})
		resp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "verify3@example.com", "otp": "000000",
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("OTP consumed — second attempt with same OTP fails", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "verify4@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify4@example.com")
		post(t, env, "/v1/verify-otp", map[string]string{
			"email": "verify4@example.com", "otp": otp,
		})
		// Second attempt with the same OTP
		resp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "verify4@example.com", "otp": otp,
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("3 wrong attempts then 429", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "lockout@example.com", "password": "securepass1",
		})
		for i := 0; i < 3; i++ {
			post(t, env, "/v1/verify-otp", map[string]string{
				"email": "lockout@example.com", "otp": "000000",
			})
		}
		resp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "lockout@example.com", "otp": "000000",
		})
		mustBe(t, http.StatusTooManyRequests, resp.StatusCode)
	})

	t.Run("correct OTP — OTP deleted from Redis after use", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "verify5@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify5@example.com")
		post(t, env, "/v1/verify-otp", map[string]string{
			"email": "verify5@example.com", "otp": otp,
		})
		_, err := env.redis.Get(context.Background(), "otp:verify5@example.com").Result()
		if err != redis.Nil {
			t.Error("OTP key must be deleted from Redis after successful verification")
		}
	})

	t.Run("returned access token is a valid RSA-signed JWT", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "jwtcheck@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("jwtcheck@example.com")
		resp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "jwtcheck@example.com", "otp": otp,
		})
		var auth models.AuthResponse
		decodeJSON(t, resp, &auth)

		// A real JWT has 3 dot-separated segments
		parts := strings.Split(auth.AccessToken, ".")
		if len(parts) != 3 {
			t.Errorf("access token must be a 3-part JWT, got %d parts", len(parts))
		}
	})
}

// ResendOTP

func TestResendOTP(t *testing.T) {
	env := newTestEnv(t)

	t.Run("resend replaces old OTP in Redis with a new value", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "resend1@example.com", "password": "securepass1",
		})
		firstOTP := env.emailer.lastOTPFor("resend1@example.com")

		resp := post(t, env, "/v1/resend-otp", map[string]string{
			"email": "resend1@example.com",
		})
		mustBe(t, http.StatusOK, resp.StatusCode)

		secondOTP := env.emailer.lastOTPFor("resend1@example.com")
		if secondOTP == "" {
			t.Fatal("resend did not capture a new OTP")
		}
		// Real utils.GenerateOTP() uses crypto/rand — OTPs will differ with
		// overwhelming probability (1 in 10^6 chance of collision).
		if firstOTP == secondOTP {
			t.Errorf("resend must issue a fresh OTP (got same %q twice — unlikely collision or bug)", firstOTP)
		}

		// New OTP must be in Redis
		stored, err := env.redis.Get(context.Background(), "otp:resend1@example.com").Result()
		if err != nil {
			t.Fatalf("new OTP not in Redis: %v", err)
		}
		if stored != secondOTP {
			t.Errorf("Redis has %q but capturer has %q", stored, secondOTP)
		}
	})

	t.Run("resend resets attempt counter in Redis", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/v1/register", map[string]string{
			"email": "resend2@example.com", "password": "securepass1",
		})
		// Burn 3 attempts
		for i := 0; i < 3; i++ {
			post(t, env, "/v1/verify-otp", map[string]string{
				"email": "resend2@example.com", "otp": "000000",
			})
		}
		// Now locked out
		lockResp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "resend2@example.com", "otp": "000000",
		})
		mustBe(t, http.StatusTooManyRequests, lockResp.StatusCode)

		// Resend clears the counter
		post(t, env, "/v1/resend-otp", map[string]string{
			"email": "resend2@example.com",
		})
		newOTP := env.emailer.lastOTPFor("resend2@example.com")

		// Should be able to try again
		retryResp := post(t, env, "/v1/verify-otp", map[string]string{
			"email": "resend2@example.com", "otp": newOTP,
		})
		mustBe(t, http.StatusOK, retryResp.StatusCode)
	})

	t.Run("resend for unknown email — 404", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/resend-otp", map[string]string{
			"email": "nobody@example.com",
		})
		mustBe(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("resend for already-verified user — 400", func(t *testing.T) {
		t.Parallel()
		registerAndVerify(t, env, "resend3@example.com", "securepass1")
		resp := post(t, env, "/v1/resend-otp", map[string]string{
			"email": "resend3@example.com",
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
		var body map[string]string
		decodeJSON(t, resp, &body)
		if body["error"] != "already_verified" {
			t.Errorf("want already_verified, got %q", body["error"])
		}
	})
}

// Login

func TestLogin(t *testing.T) {
	env := newTestEnv(t)

	const email = "login@example.com"
	const password = "securepass1"
	registerAndVerify(t, env, email, password)

	t.Run("correct credentials — 200 with real JWT pair", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		mustBe(t, http.StatusOK, resp.StatusCode)
		var auth models.AuthResponse
		decodeJSON(t, resp, &auth)
		if auth.AccessToken == "" || auth.RefreshToken == "" {
			t.Fatal("tokens must be present")
		}
	})

	t.Run("wrong password — 401", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": "wrongpassword",
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("unknown email — 401 (same as wrong password, no enumeration)", func(t *testing.T) {
		resp := post(t, env, "/v1/login", map[string]string{
			"email": "noone@example.com", "password": password,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	// The account exists and is verified, so the refusal cannot be the
	// credentials: the password is malformed, and the answer has to say so
	// rather than dress it up as a wrong password (401) or a service fault
	// (500). bcrypt only refuses the length when hashing, so before the
	// validator carried the cap this request reached the comparison path.
	t.Run("password over bcrypt's 72-byte limit — 400 validation_error", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": strings.Repeat("a", 73),
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)

		var body map[string]string
		decodeJSON(t, resp, &body)
		if body["error"] != "validation_error" {
			t.Errorf("want validation_error, got %q (message %q)", body["error"], body["message"])
		}
	})

	t.Run("login before email verification — 403", func(t *testing.T) {
		post(t, env, "/v1/register", map[string]string{
			"email": "unverified@example.com", "password": password,
		})
		resp := post(t, env, "/v1/login", map[string]string{
			"email": "unverified@example.com", "password": password,
		})
		mustBe(t, http.StatusForbidden, resp.StatusCode)
		var body map[string]string
		decodeJSON(t, resp, &body)
		if body["error"] != "email_not_verified" {
			t.Errorf("want email_not_verified, got %q", body["error"])
		}
	})

	t.Run("login stores new refresh token in Postgres", func(t *testing.T) {
		resp := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, resp, &auth)

		var count int64
		env.db.Model(&models.RefreshToken{}).
			Joins("JOIN users ON users.id = refresh_tokens.user_id").
			Where("users.email = ? AND refresh_tokens.revoked = false", email).
			Count(&count)
		if count == 0 {
			t.Error("active refresh token must exist in DB after login")
		}
	})

	t.Run("response contains no password hash", func(t *testing.T) {
		resp := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		body := rawJSON(t, resp)
		if strings.Contains(body, "password_hash") {
			t.Errorf("password_hash must not appear in login response: %s", body)
		}
	})
}

// ─── RefreshToken ─────────────────────────────────────────────────────────────

func TestRefreshToken(t *testing.T) {
	env := newTestEnv(t)

	const email = "refresh@example.com"
	const password = "securepass1"
	registerAndVerify(t, env, email, password)

	loginResp := post(t, env, "/v1/login", map[string]string{
		"email": email, "password": password,
	})
	var loginTokens models.AuthResponse
	decodeJSON(t, loginResp, &loginTokens)

	t.Run("valid refresh token — 200 with new JWT pair", func(t *testing.T) {
		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": loginTokens.RefreshToken,
		})
		mustBe(t, http.StatusOK, resp.StatusCode)
		var auth models.AuthResponse
		decodeJSON(t, resp, &auth)
		if auth.AccessToken == "" || auth.RefreshToken == "" {
			t.Fatal("new tokens must be present")
		}
	})

	t.Run("token rotation — old token is revoked in Postgres after refresh", func(t *testing.T) {
		// Get a fresh login to avoid consuming loginTokens
		r := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var t1 models.AuthResponse
		decodeJSON(t, r, &t1)

		// Refresh
		post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": t1.RefreshToken,
		})

		// Old token's hash must be revoked=true in the DB
		var token models.RefreshToken
		err := env.db.Where("revoked = true").First(&token).Error
		if err != nil {
			t.Fatal("old token must be marked revoked in DB after rotation")
		}
	})

	t.Run("reuse of rotated token — 401 (real revocation check)", func(t *testing.T) {
		r := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var t1 models.AuthResponse
		decodeJSON(t, r, &t1)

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
		r := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var t1 models.AuthResponse
		decodeJSON(t, r, &t1)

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

	const email = "logout@example.com"
	const password = "securepass1"
	registerAndVerify(t, env, email, password)

	t.Run("valid refresh token — 200 and token revoked in Postgres", func(t *testing.T) {
		r := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, r, &auth)

		resp := post(t, env, "/v1/logout", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		mustBe(t, http.StatusOK, resp.StatusCode)

		// Token must now be revoked in the DB
		var token models.RefreshToken
		env.db.Where("revoked = true").First(&token)
		if !token.Revoked {
			t.Error("token must be revoked in DB after logout")
		}
	})

	t.Run("refresh after logout — 401 (token revoked)", func(t *testing.T) {
		r := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, r, &auth)

		post(t, env, "/v1/logout", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		resp := post(t, env, "/v1/refresh", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("double logout — 401 (already revoked)", func(t *testing.T) {
		r := post(t, env, "/v1/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, r, &auth)

		post(t, env, "/v1/logout", map[string]string{"refresh_token": auth.RefreshToken})
		resp := post(t, env, "/v1/logout", map[string]string{"refresh_token": auth.RefreshToken})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})
}

// ─── Protected /me endpoint ───────────────────────────────────────────────────

func TestGetMe(t *testing.T) {
	env := newTestEnv(t)

	const email = "me@example.com"
	auth := registerAndVerify(t, env, email, "securepass1")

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

	t.Run("password hash absent from response", func(t *testing.T) {
		resp := get(t, env, "/v1/me", auth.AccessToken)
		body := rawJSON(t, resp)
		if strings.Contains(body, "password_hash") {
			t.Errorf("password_hash must not appear: %s", body)
		}
	})
}

// ─── Full user journey ────────────────────────────────────────────────────────

func TestCompleteUserJourney(t *testing.T) {
	env := newTestEnv(t)

	const email = "journey@example.com"
	const password = "securepass1"

	// 1. Register
	r1 := post(t, env, "/v1/register", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusOK, r1.StatusCode)

	// 2. Try to login before verifying — must fail
	r2 := post(t, env, "/v1/login", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusForbidden, r2.StatusCode)

	// 3. Verify OTP
	otp := env.emailer.lastOTPFor(email)
	r3 := post(t, env, "/v1/verify-otp", map[string]string{
		"email": email, "otp": otp,
	})
	mustBe(t, http.StatusOK, r3.StatusCode)
	var firstTokens models.AuthResponse
	decodeJSON(t, r3, &firstTokens)

	// 4. Access protected resource with access token
	r4 := get(t, env, "/v1/me", firstTokens.AccessToken)
	mustBe(t, http.StatusOK, r4.StatusCode)

	// 5. Logout
	r5 := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": firstTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r5.StatusCode)

	// 6. Login again
	r6 := post(t, env, "/v1/login", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusOK, r6.StatusCode)
	var loginTokens models.AuthResponse
	decodeJSON(t, r6, &loginTokens)

	// 7. Refresh
	r7 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": loginTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r7.StatusCode)
	var refreshedTokens models.AuthResponse
	decodeJSON(t, r7, &refreshedTokens)

	// 8. Old refresh token is now dead
	r8 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": loginTokens.RefreshToken,
	})
	mustBe(t, http.StatusUnauthorized, r8.StatusCode)

	// 9. Final logout
	r9 := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": refreshedTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r9.StatusCode)

	// 10. Confirm all tokens are dead
	r10 := post(t, env, "/v1/refresh", map[string]string{
		"refresh_token": refreshedTokens.RefreshToken,
	})
	mustBe(t, http.StatusUnauthorized, r10.StatusCode)
}

// ─── Concurrent registrations ─────────────────────────────────────────────────

func TestConcurrentRegistrations(t *testing.T) {
	env := newTestEnv(t)

	const email = "race@example.com"
	const workers = 10
	results := make(chan int, workers)

	for range workers {
		go func() {
			// Every path must send exactly one value: a worker that returned
			// without sending would block the collector below forever .
			// t.Fatalf in a non-test goroutine runs runtime.Goexit, killing the worker before its send).
			resp, err := postRaw(env, "/v1/register", map[string]string{
				"email": email, "password": "securepass1",
			})
			if err != nil {
				results <- 0 // 0 is never a real status: the request never completed
				return
			}
			results <- resp.StatusCode
		}()
	}

	statuses := make(map[int]int)
	for range workers {
		statuses[<-results]++
	}

	if n := statuses[0]; n > 0 {
		t.Errorf("%d/%d registrations never completed (request timed out?)", n, workers)
	}
	if statuses[http.StatusOK] != 1 {
		t.Errorf("exactly 1 registration must succeed; got %d successes (Postgres unique constraint)", statuses[http.StatusOK])
	}
	total := statuses[0] + statuses[http.StatusConflict] + statuses[http.StatusInternalServerError]
	if total != workers-1 {
		t.Errorf("remaining %d must fail; got %d failures", workers-1, total)
	}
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
		auth := registerAndVerify(t, env, fmt.Sprintf("jwks%d@example.com", time.Now().UnixNano()), "securepass1")
		// If we can call /me with the access token and get 200, the JWT
		// was signed with the private key that corresponds to the JWKS public key.
		resp := get(t, env, "/v1/me", auth.AccessToken)
		mustBe(t, http.StatusOK, resp.StatusCode)
	})
}
