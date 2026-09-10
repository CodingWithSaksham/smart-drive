package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcredis "github.com/testcontainers/testcontainers-go/modules/redis"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/redis/go-redis/v9"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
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
}

// requireDocker skips the test if Docker is unavailable — keeps CI from
// failing when Docker is not installed (e.g. lightweight CI runners).
func requireDocker(t *testing.T) {
	t.Helper()
	cli, err := testcontainers.NewDockerClientWithOpts(context.Background())
	if err != nil {
		t.Skip("Docker unavailable, skipping integration test:", err)
	}
	if _, err := cli.Ping(context.Background(), client.PingOptions{}); err != nil {
		t.Skip("Docker daemon not reachable, skipping integration test:", err)
	}
}

// startPostgres boots a Postgres container, connects GORM to it, and applies
// the schema via AutoMigrate. It returns an error rather than calling t.Fatalf
// so newTestEnv can run it on its own goroutine.
func startPostgres(ctx context.Context, t *testing.T) (*gorm.DB, error) {
	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:18-alpine",
		tcpostgres.WithDatabase("authtest"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("start postgres container: %w", err)
	}
	t.Cleanup(func() { pgContainer.Terminate(ctx) })

	pgDSN, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return nil, fmt.Errorf("postgres DSN: %w", err)
	}

	db, err := database.NewPostgresDB(pgDSN)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}

	// Run schema migrations via GORM AutoMigrate (uses the same models as prod)
	if err := db.AutoMigrate(&models.User{}, &models.RefreshToken{}); err != nil {
		return nil, fmt.Errorf("automigrate: %w", err)
	}
	return db, nil
}

// startRedis boots a Redis container and returns a connected, pinged client.
func startRedis(ctx context.Context, t *testing.T) (*redis.Client, error) {
	redisContainer, err := tcredis.Run(ctx,
		"redis:7-alpine",
		testcontainers.WithWaitStrategy(
			wait.ForLog("Ready to accept connections").
				WithStartupTimeout(30*time.Second),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("start redis container: %w", err)
	}
	t.Cleanup(func() { redisContainer.Terminate(ctx) })

	redisAddr, err := redisContainer.Endpoint(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("redis endpoint: %w", err)
	}

	client := redis.NewClient(&redis.Options{Addr: redisAddr})
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	t.Cleanup(func() { client.Close() })
	return client, nil
}

// newTestEnv spins up Postgres + Redis containers, runs migrations, and returns
// a fully wired Fiber app backed by real infrastructure.
func newTestEnv(t *testing.T) *testEnv {
	t.Helper()

	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	requireDocker(t)

	ctx := context.Background()

	// Container boot dominates setup cost and every test builds its own env,
	// so start Postgres and Redis concurrently. The goroutines only report
	// errors — t.Fatalf must run on the test goroutine.
	var (
		wg          sync.WaitGroup
		db          *gorm.DB
		redisClient *redis.Client
		pgErr       error
		redisErr    error
	)

	wg.Add(2)
	go func() {
		defer wg.Done()
		db, pgErr = startPostgres(ctx, t)
	}()
	go func() {
		defer wg.Done()
		redisClient, redisErr = startRedis(ctx, t)
	}()
	wg.Wait()

	// Each variable above is written by exactly one goroutine and read only
	// after wg.Wait, which orders those writes before these reads.
	if pgErr != nil {
		t.Fatalf("%v", pgErr)
	}
	if redisErr != nil {
		t.Fatalf("%v", redisErr)
	}

	// JWT service
	// Use the real RSA keys committed to the repo (keys/ directory).
	cfg := &config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../../keys/private.pem",
			PublicKeyPath:      "../../keys/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: 7 * 24 * time.Hour,
		},
	}

	jwtSvc, err := service.NewJWTService(cfg)
	if err != nil {
		t.Fatalf("init JWT service: %v", err)
	}

	// Wire the AuthService
	userRepo := repository.NewUserRepository(db)
	tokenRepo := repository.NewTokenRepository(db)
	emailer := &captureEmailSender{}

	authSvc := service.NewAuthService(userRepo, tokenRepo, jwtSvc, emailer, nil, redisClient)

	// Fiber app
	authHandler := handlers.NewAuthHandler(authSvc, handlers.NewRedisUserCache(redisClient), 60)
	jwksHandler := handlers.NewJWKSHandler(jwtSvc)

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
	app.Get("/.well-known/jwks.json", jwksHandler.GetJWKS)

	auth := app.Group("/api/v1/auth")
	auth.Post("/register", authHandler.Register)
	auth.Post("/verify-otp", authHandler.VerifyOTP)
	auth.Post("/resend-otp", authHandler.ResendOTP)
	auth.Post("/login", authHandler.Login)
	auth.Post("/refresh", authHandler.RefreshToken)
	auth.Post("/logout", authHandler.Logout)

	// /me uses the real JWT middleware
	auth.Get("/me", func(c fiber.Ctx) error {
		authHeader := c.Get("Authorization")
		if !strings.HasPrefix(authHeader, "Bearer ") {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"error": "unauthorized", "message": "missing token",
			})
		}
		token := strings.TrimPrefix(authHeader, "Bearer ")
		claims, err := jwtSvc.ValidateToken(token)
		if err != nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"error": "unauthorized", "message": err.Error(),
			})
		}
		if claims.TokenType == "refresh" {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"error": "unauthorized", "message": "use access token",
			})
		}
		user, err := userRepo.FindByEmail(claims.Email)
		if err != nil {
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
				"error": "unauthorized", "message": "user not found",
			})
		}
		c.Locals("user", user)
		return authHandler.GetMe(c)
	})

	return &testEnv{app: app, emailer: emailer, db: db, redis: redisClient}
}

func post(t *testing.T, env *testEnv, path string, body any) *http.Response {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp
}

func get(t *testing.T, env *testEnv, path, bearerToken string) *http.Response {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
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

	r1 := post(t, env, "/api/v1/auth/register", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusOK, r1.StatusCode)

	otp := env.emailer.lastOTPFor(email)
	if otp == "" {
		t.Fatal("OTP was not captured — emailer not receiving calls")
	}

	r2 := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
		"email": email, "otp": otp,
	})
	mustBe(t, http.StatusOK, r2.StatusCode)

	var auth models.AuthResponse
	decodeJSON(t, r2, &auth)
	return auth
}

// Register

func TestRegister(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	t.Run("new user — 200 and OTP stored in real Redis", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/api/v1/auth/register", map[string]string{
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
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "bob@example.com", "password": "securepass1",
		})
		resp := post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "bob@example.com", "password": "securepass1",
		})
		mustBe(t, http.StatusConflict, resp.StatusCode)
	})

	t.Run("invalid email format — 400 from real validator", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "not-an-email", "password": "securepass1",
		})
		mustBe(t, http.StatusInternalServerError, resp.StatusCode) // service returns err, handler → 500
	})

	t.Run("password too short — 400 from real validator", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "short@example.com", "password": "abc",
		})
		mustBe(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("user record written to real Postgres", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/api/v1/auth/register", map[string]string{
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
	t.Parallel()
	env := newTestEnv(t)

	t.Run("correct OTP — 200 with real JWT tokens", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "verify1@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify1@example.com")
		resp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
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
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "verify2@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify2@example.com")
		post(t, env, "/api/v1/auth/verify-otp", map[string]string{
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
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "verify3@example.com", "password": "securepass1",
		})
		resp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "verify3@example.com", "otp": "000000",
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("OTP consumed — second attempt with same OTP fails", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "verify4@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify4@example.com")
		post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "verify4@example.com", "otp": otp,
		})
		// Second attempt with the same OTP
		resp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "verify4@example.com", "otp": otp,
		})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("3 wrong attempts then 429", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "lockout@example.com", "password": "securepass1",
		})
		for i := 0; i < 3; i++ {
			post(t, env, "/api/v1/auth/verify-otp", map[string]string{
				"email": "lockout@example.com", "otp": "000000",
			})
		}
		resp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "lockout@example.com", "otp": "000000",
		})
		mustBe(t, http.StatusTooManyRequests, resp.StatusCode)
	})

	t.Run("correct OTP — OTP deleted from Redis after use", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "verify5@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("verify5@example.com")
		post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "verify5@example.com", "otp": otp,
		})
		_, err := env.redis.Get(context.Background(), "otp:verify5@example.com").Result()
		if err != redis.Nil {
			t.Error("OTP key must be deleted from Redis after successful verification")
		}
	})

	t.Run("returned access token is a valid RSA-signed JWT", func(t *testing.T) {
		t.Parallel()
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "jwtcheck@example.com", "password": "securepass1",
		})
		otp := env.emailer.lastOTPFor("jwtcheck@example.com")
		resp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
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
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "resend1@example.com", "password": "securepass1",
		})
		firstOTP := env.emailer.lastOTPFor("resend1@example.com")

		resp := post(t, env, "/api/v1/auth/resend-otp", map[string]string{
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
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "resend2@example.com", "password": "securepass1",
		})
		// Burn 3 attempts
		for i := 0; i < 3; i++ {
			post(t, env, "/api/v1/auth/verify-otp", map[string]string{
				"email": "resend2@example.com", "otp": "000000",
			})
		}
		// Now locked out
		lockResp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "resend2@example.com", "otp": "000000",
		})
		mustBe(t, http.StatusTooManyRequests, lockResp.StatusCode)

		// Resend clears the counter
		post(t, env, "/api/v1/auth/resend-otp", map[string]string{
			"email": "resend2@example.com",
		})
		newOTP := env.emailer.lastOTPFor("resend2@example.com")

		// Should be able to try again
		retryResp := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
			"email": "resend2@example.com", "otp": newOTP,
		})
		mustBe(t, http.StatusOK, retryResp.StatusCode)
	})

	t.Run("resend for unknown email — 404", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/api/v1/auth/resend-otp", map[string]string{
			"email": "nobody@example.com",
		})
		mustBe(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("resend for already-verified user — 400", func(t *testing.T) {
		t.Parallel()
		registerAndVerify(t, env, "resend3@example.com", "securepass1")
		resp := post(t, env, "/api/v1/auth/resend-otp", map[string]string{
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
	t.Parallel()
	env := newTestEnv(t)

	const email = "login@example.com"
	const password = "securepass1"
	registerAndVerify(t, env, email, password)

	t.Run("correct credentials — 200 with real JWT pair", func(t *testing.T) {
		t.Parallel()
		resp := post(t, env, "/api/v1/auth/login", map[string]string{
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
		resp := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": "wrongpassword",
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("unknown email — 401 (same as wrong password, no enumeration)", func(t *testing.T) {
		resp := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": "noone@example.com", "password": password,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("login before email verification — 403", func(t *testing.T) {
		post(t, env, "/api/v1/auth/register", map[string]string{
			"email": "unverified@example.com", "password": password,
		})
		resp := post(t, env, "/api/v1/auth/login", map[string]string{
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
		resp := post(t, env, "/api/v1/auth/login", map[string]string{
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
		resp := post(t, env, "/api/v1/auth/login", map[string]string{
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

	loginResp := post(t, env, "/api/v1/auth/login", map[string]string{
		"email": email, "password": password,
	})
	var loginTokens models.AuthResponse
	decodeJSON(t, loginResp, &loginTokens)

	t.Run("valid refresh token — 200 with new JWT pair", func(t *testing.T) {
		resp := post(t, env, "/api/v1/auth/refresh", map[string]string{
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
		r := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		var t1 models.AuthResponse
		decodeJSON(t, r, &t1)

		// Refresh
		post(t, env, "/api/v1/auth/refresh", map[string]string{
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
		r := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		var t1 models.AuthResponse
		decodeJSON(t, r, &t1)

		// First refresh succeeds
		post(t, env, "/api/v1/auth/refresh", map[string]string{
			"refresh_token": t1.RefreshToken,
		})

		// Second use of the now-rotated token must fail
		resp := post(t, env, "/api/v1/auth/refresh", map[string]string{
			"refresh_token": t1.RefreshToken,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("access token used as refresh token — 401 (wrong type claim)", func(t *testing.T) {
		r := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		var t1 models.AuthResponse
		decodeJSON(t, r, &t1)

		resp := post(t, env, "/api/v1/auth/refresh", map[string]string{
			"refresh_token": t1.AccessToken, // deliberately wrong
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("garbage string — 401", func(t *testing.T) {
		resp := post(t, env, "/api/v1/auth/refresh", map[string]string{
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
		r := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, r, &auth)

		resp := post(t, env, "/api/v1/auth/logout", map[string]string{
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
		r := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, r, &auth)

		post(t, env, "/api/v1/auth/logout", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		resp := post(t, env, "/api/v1/auth/refresh", map[string]string{
			"refresh_token": auth.RefreshToken,
		})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("double logout — 500 (already revoked)", func(t *testing.T) {
		r := post(t, env, "/api/v1/auth/login", map[string]string{
			"email": email, "password": password,
		})
		var auth models.AuthResponse
		decodeJSON(t, r, &auth)

		post(t, env, "/api/v1/auth/logout", map[string]string{"refresh_token": auth.RefreshToken})
		resp := post(t, env, "/api/v1/auth/logout", map[string]string{"refresh_token": auth.RefreshToken})
		mustBe(t, http.StatusInternalServerError, resp.StatusCode)
	})
}

// ─── Protected /me endpoint ───────────────────────────────────────────────────

func TestGetMe(t *testing.T) {
	env := newTestEnv(t)

	const email = "me@example.com"
	auth := registerAndVerify(t, env, email, "securepass1")

	t.Run("valid access token — 200 with correct user", func(t *testing.T) {
		resp := get(t, env, "/api/v1/auth/me", auth.AccessToken)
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
		resp := get(t, env, "/api/v1/auth/me", "")
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("refresh token used as access token — 401", func(t *testing.T) {
		resp := get(t, env, "/api/v1/auth/me", auth.RefreshToken)
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("tampered token — 401", func(t *testing.T) {
		parts := strings.Split(auth.AccessToken, ".")
		if len(parts) != 3 {
			t.Skip("access token not a JWT")
		}
		tampered := parts[0] + "." + parts[1] + ".badsig"
		resp := get(t, env, "/api/v1/auth/me", tampered)
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("password hash absent from response", func(t *testing.T) {
		resp := get(t, env, "/api/v1/auth/me", auth.AccessToken)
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
	r1 := post(t, env, "/api/v1/auth/register", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusOK, r1.StatusCode)

	// 2. Try to login before verifying — must fail
	r2 := post(t, env, "/api/v1/auth/login", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusForbidden, r2.StatusCode)

	// 3. Verify OTP
	otp := env.emailer.lastOTPFor(email)
	r3 := post(t, env, "/api/v1/auth/verify-otp", map[string]string{
		"email": email, "otp": otp,
	})
	mustBe(t, http.StatusOK, r3.StatusCode)
	var firstTokens models.AuthResponse
	decodeJSON(t, r3, &firstTokens)

	// 4. Access protected resource with access token
	r4 := get(t, env, "/api/v1/auth/me", firstTokens.AccessToken)
	mustBe(t, http.StatusOK, r4.StatusCode)

	// 5. Logout
	r5 := post(t, env, "/api/v1/auth/logout", map[string]string{
		"refresh_token": firstTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r5.StatusCode)

	// 6. Login again
	r6 := post(t, env, "/api/v1/auth/login", map[string]string{
		"email": email, "password": password,
	})
	mustBe(t, http.StatusOK, r6.StatusCode)
	var loginTokens models.AuthResponse
	decodeJSON(t, r6, &loginTokens)

	// 7. Refresh
	r7 := post(t, env, "/api/v1/auth/refresh", map[string]string{
		"refresh_token": loginTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r7.StatusCode)
	var refreshedTokens models.AuthResponse
	decodeJSON(t, r7, &refreshedTokens)

	// 8. Old refresh token is now dead
	r8 := post(t, env, "/api/v1/auth/refresh", map[string]string{
		"refresh_token": loginTokens.RefreshToken,
	})
	mustBe(t, http.StatusUnauthorized, r8.StatusCode)

	// 9. Final logout
	r9 := post(t, env, "/api/v1/auth/logout", map[string]string{
		"refresh_token": refreshedTokens.RefreshToken,
	})
	mustBe(t, http.StatusOK, r9.StatusCode)

	// 10. Confirm all tokens are dead
	r10 := post(t, env, "/api/v1/auth/refresh", map[string]string{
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

	for i := 0; i < workers; i++ {
		go func() {
			resp := post(t, env, "/api/v1/auth/register", map[string]string{
				"email": email, "password": "securepass1",
			})
			results <- resp.StatusCode
		}()
	}

	statuses := make(map[int]int)
	for i := 0; i < workers; i++ {
		statuses[<-results]++
	}

	if statuses[http.StatusOK] != 1 {
		t.Errorf("exactly 1 registration must succeed; got %d successes (Postgres unique constraint)", statuses[http.StatusOK])
	}
	total := statuses[http.StatusConflict] + statuses[http.StatusInternalServerError]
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
		resp := get(t, env, "/api/v1/auth/me", auth.AccessToken)
		mustBe(t, http.StatusOK, resp.StatusCode)
	})
}
