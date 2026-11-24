// Package smoke_test assembles the service the way a deployment does — the
// real config.Load() over a realistic environment, the real stores, the real
// constructor from internal/app — and holds the token contract to what comes
// back.
//
// What it adds over the integration suite is the deployment contract. That
// suite builds a config by hand, so nothing there ever runs Load() and its
// validate(): the settings the process refuses to start without are, to it, a
// struct literal. Here they are the environment the service is
// actually given, and a service that cannot read that environment does not
// serve at all — which is the failure a deploy sees. It also runs the app's own
// assembly under that environment rather than a partial config, so the CORS
// origin, the JWT lifetimes and the signing-key paths are the deployment's.
//
// It skips unless SMOKE_TEST is set, which only the smoke compose service sets.
// CI runs `go test ./...` inside auth-test, which compiles this package too; a
// group that failed there instead of skipping would break that job.
package smoke_test

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

const (
	// gateVar is set by the smoke compose service and by nothing else.
	gateVar = "SMOKE_TEST"

	// runCmd is the invocation the skip message names.
	runCmd = "docker compose -p smartdrive-auth-smoke -f services/auth-service/docker-compose.yml --profile smoke run --rm --build auth-smoke"

	// The pair every token must carry and every verifier pins: config.Load's
	// defaults, which the smoke service does not override.
	wantIssuer   = "auth-service"
	wantAudience = "smartdrive"

	// The accounts the journey signs in as. They are seeded directly because
	// the Google round trip needs Google; the sign-in that follows, from the
	// exchange route on, is the real one.
	userEmail  = "smoke-user@example.com"
	adminEmail = "smoke-admin@example.com"

	// bindingValue is the secret the exchange code is bound to, which the
	// browser would carry in the oauth_binding cookie.
	bindingValue = "smoke-binding"
)

// TestSmoke is the whole group. It is one journey rather than independent tests
// because every step after the first consumes what the one before it issued.
func TestSmoke(t *testing.T) {
	if os.Getenv(gateVar) == "" {
		t.Skipf("smoke group serves the assembled app over a realistic environment — run: %s", runCmd)
	}

	// Load, not a struct literal: this is the deployment's own environment, and
	// the settings validate() requires are the ones the compose service
	// supplies. A missing one fails the service here, as it would in a deploy.
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load(): %v", err)
	}

	db, err := database.NewPostgresDB(cfg.Database.URL)
	if err != nil {
		t.Fatalf("connect to postgres: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("get the pool: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	redisClient, err := database.NewRedisClient(cfg.Redis.URL)
	if err != nil {
		t.Fatalf("connect to redis: %v", err)
	}
	t.Cleanup(func() { _ = redisClient.Close() })

	// The limiter is the production one, ten requests a minute per client
	// address, unsubstituted. The counters are cleared between the phases that
	// would otherwise meet it.
	fiberApp, err := app.New(cfg, app.Deps{DB: db, Redis: redisClient})
	if err != nil {
		t.Fatalf("app.New(): %v", err)
	}

	seedUsers(t, db)
	clearRateLimits(t, redisClient)

	// The service a sign-in is issued by. Only the Google round trip is
	// replaced; the exchange route that hands the tokens over is the real one.
	jwtService, err := service.NewJWTService(cfg)
	if err != nil {
		t.Fatalf("service.NewJWTService(): %v", err)
	}
	userRepo, tokenRepo := repository.NewUserRepository(db), repository.NewTokenRepository(db)
	authService := service.NewAuthService(userRepo, tokenRepo, jwtService, nil, redisClient)

	// do is the only way this test reaches the service: the real app, real
	// middleware, real route table.
	do := func(reqT *testing.T, method, path, token string, body any, cookies ...*http.Cookie) (int, []byte) {
		reqT.Helper()

		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				reqT.Fatalf("marshal body: %v", err)
			}
			reader = bytes.NewReader(raw)
		}

		req := httptest.NewRequest(method, path, reader)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}

		resp, err := fiberApp.Test(req, fiber.TestConfig{Timeout: 60 * time.Second})
		if err != nil {
			reqT.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()

		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			reqT.Fatalf("read %s %s: %v", method, path, err)
		}
		return resp.StatusCode, raw
	}

	// signIn issues a session for the seeded account the way a Google sign-in
	// ends — a token pair parked behind an exchange code — and redeems it
	// through the route the frontend uses.
	signIn := func(reqT *testing.T, email string) models.AuthResponse {
		reqT.Helper()

		user, err := userRepo.FindByEmail(email)
		if err != nil {
			reqT.Fatalf("find %s: %v", email, err)
		}
		access, err := jwtService.GenerateAccessToken(user)
		if err != nil {
			reqT.Fatalf("mint access token: %v", err)
		}
		refresh, err := jwtService.GenerateRefreshToken(user)
		if err != nil {
			reqT.Fatalf("mint refresh token: %v", err)
		}
		if err := tokenRepo.Create(&models.RefreshToken{
			ID:        uuid.New(),
			UserID:    user.ID,
			TokenHash: utils.HashToken(refresh),
			ExpiresAt: time.Now().Add(cfg.JWT.RefreshTokenExpiry),
			CreatedAt: time.Now(),
		}); err != nil {
			reqT.Fatalf("store refresh token: %v", err)
		}
		code, err := authService.CreateOAuthExchangeCode(context.Background(), &models.AuthResponse{
			AccessToken: access, RefreshToken: refresh, TokenType: "Bearer", User: user,
		}, bindingValue)
		if err != nil {
			reqT.Fatalf("create exchange code: %v", err)
		}

		status, body := do(reqT, http.MethodPost, "/v1/oauth/exchange", "",
			map[string]string{"code": code},
			&http.Cookie{Name: "oauth_binding", Value: bindingValue})
		if status != http.StatusOK {
			reqT.Fatalf("exchange: status %d, want 200 (%s)", status, body)
		}
		var tokens models.AuthResponse
		if err := json.Unmarshal(body, &tokens); err != nil {
			reqT.Fatalf("decode exchange body %s: %v", body, err)
		}
		if tokens.AccessToken == "" || tokens.RefreshToken == "" {
			reqT.Fatalf("exchange returned no token pair: %s", body)
		}
		return tokens
	}

	t.Run("the probes answer from the real router", func(t *testing.T) {
		// The bodies are asserted whole, not merely for a 200: naming no
		// dependency is the point of these routes, and these are the documents
		// a caller receives.
		for _, path := range []string{"/healthz", "/ready", "/health"} {
			status, body := do(t, http.MethodGet, path, "", nil)
			if status != http.StatusOK {
				t.Errorf("GET %s: status %d, want 200 (%s)", path, status, body)
			}
			if got := string(body); got != `{"status":"ok"}` {
				t.Errorf("GET %s: body %s, want {\"status\":\"ok\"} — it must name no dependency", path, got)
			}
		}
	})

	var userAccess, userRefresh, refreshedAccess string

	t.Run("exchange, me, refresh and logout through the real routes", func(t *testing.T) {
		tokens := signIn(t, userEmail)
		userAccess, userRefresh = tokens.AccessToken, tokens.RefreshToken

		// /me is the one route behind the real RequireAuth — the middleware the
		// integration suite used to reimplement rather than run.
		status, body := do(t, http.MethodGet, "/v1/me", userAccess, nil)
		if status != http.StatusOK {
			t.Fatalf("me: status %d, want 200 (%s)", status, body)
		}
		var me models.User
		if err := json.Unmarshal(body, &me); err != nil {
			t.Fatalf("decode me body %s: %v", body, err)
		}
		if me.Email != userEmail {
			t.Errorf("me: email %q, want %q", me.Email, userEmail)
		}

		// A refresh token is not an access token, and the real middleware is
		// what has to refuse it.
		status, body = do(t, http.MethodGet, "/v1/me", userRefresh, nil)
		if status != http.StatusUnauthorized {
			t.Errorf("me with a refresh token: status %d, want 401 (%s)", status, body)
		}

		status, body = do(t, http.MethodPost, "/v1/refresh", "", map[string]string{
			"refresh_token": userRefresh,
		})
		if status != http.StatusOK {
			t.Fatalf("refresh: status %d, want 200 (%s)", status, body)
		}
		var refreshed models.AuthResponse
		if err := json.Unmarshal(body, &refreshed); err != nil {
			t.Fatalf("decode refresh body %s: %v", body, err)
		}
		refreshedAccess = refreshed.AccessToken

		// Rotation, observed from outside: the token just spent is dead.
		status, body = do(t, http.MethodPost, "/v1/refresh", "", map[string]string{
			"refresh_token": userRefresh,
		})
		if status != http.StatusUnauthorized {
			t.Errorf("reusing the rotated refresh token: status %d, want 401 (%s)", status, body)
		}

		status, body = do(t, http.MethodPost, "/v1/logout", "", map[string]string{
			"refresh_token": refreshed.RefreshToken,
		})
		if status != http.StatusOK {
			t.Fatalf("logout: status %d, want 200 (%s)", status, body)
		}

		status, body = do(t, http.MethodPost, "/v1/refresh", "", map[string]string{
			"refresh_token": refreshed.RefreshToken,
		})
		if status != http.StatusUnauthorized {
			t.Errorf("refresh after logout: status %d, want 401 (%s)", status, body)
		}
	})

	t.Run("the tokens verify against the key the service publishes", func(t *testing.T) {
		if refreshedAccess == "" {
			t.Fatal("the journey issued no access token")
		}

		status, body := do(t, http.MethodGet, "/.well-known/jwks.json", "", nil)
		if status != http.StatusOK {
			t.Fatalf("jwks: status %d, want 200 (%s)", status, body)
		}
		var doc service.JWKS
		if err := json.Unmarshal(body, &doc); err != nil {
			t.Fatalf("decode jwks %s: %v", body, err)
		}
		if len(doc.Keys) == 0 {
			t.Fatalf("the service published an empty key set: %s", body)
		}

		// One document, one path. The convenience alias was removed, so a 200
		// here is the assembled route table registering it again.
		status, goneBody := do(t, http.MethodGet, "/jwks", "", nil)
		if status != http.StatusNotFound {
			t.Errorf("/jwks: status %d, want 404 — the service serves the document on one path only (%s)", status, goneBody)
		}

		header, claims := splitToken(t, refreshedAccess)
		kid, _ := header["kid"].(string)
		if kid == "" {
			t.Fatalf("the access token carries no kid header: %v", header)
		}

		// Selection by kid: a verifier picks the key the token names, rather
		// than falling back to the only key in the set.
		var key *service.JWKSKey
		for i := range doc.Keys {
			if doc.Keys[i].Kid == kid {
				key = &doc.Keys[i]
			}
		}
		if key == nil {
			t.Fatalf("no key in the published set carries the kid %q the token names", kid)
		}
		if key.Kty != "RSA" || key.Alg != "RS256" || key.Use != "sig" {
			t.Errorf("key %s: kty/alg/use = %s/%s/%s, want RSA/RS256/sig", kid, key.Kty, key.Alg, key.Use)
		}

		// The signature is checked with the public key rebuilt from the
		// document's own n and e, so a token cannot verify here unless the
		// service really signed it with the key it publishes.
		_, err := jwt.ParseWithClaims(refreshedAccess, jwt.MapClaims{},
			func(*jwt.Token) (any, error) { return publicKeyFrom(t, *key), nil },
			jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
			jwt.WithIssuer(wantIssuer),
			jwt.WithAudience(wantAudience),
		)
		if err != nil {
			t.Fatalf("the token does not verify against the key the service published: %v", err)
		}

		wantClaim(t, claims, "iss", wantIssuer)
		wantClaim(t, claims, "aud", wantAudience)
		sub, _ := claims["sub"].(string)
		if sub == "" {
			t.Error("the access token carries no sub")
		}
		if got, _ := claims["user_id"].(string); got != sub {
			t.Errorf("user_id %q, want the subject %q", got, sub)
		}
		if _, ok := claims["exp"]; !ok {
			t.Error("the access token carries no exp")
		}
		if _, ok := claims["iat"]; !ok {
			t.Error("the access token carries no iat")
		}

		// The refresh half of the contract: the same identity, no role. A
		// refresh token is not used for authorization, so a role on it would be
		// a claim nothing checks.
		_, refreshClaims := splitToken(t, userRefresh)
		wantClaim(t, refreshClaims, "iss", wantIssuer)
		wantClaim(t, refreshClaims, "aud", wantAudience)
		if got, _ := refreshClaims["type"].(string); got != "refresh" {
			t.Errorf("the refresh token's type is %q, want \"refresh\"", got)
		}
		if role, ok := refreshClaims["role"]; ok {
			t.Errorf("the refresh token carries role %v, want no role at all", role)
		}
	})

	t.Run("both roles reach the token", func(t *testing.T) {
		// The journey has spent most of the ten-requests-a-minute budget the
		// real router enforces on /v1, from this one address.
		clearRateLimits(t, redisClient)

		if _, claims := splitToken(t, refreshedAccess); claims["role"] != models.RoleUser {
			t.Errorf("the ordinary account's access token carries role %v, want %q", claims["role"], models.RoleUser)
		}

		admin := signIn(t, adminEmail)

		if _, claims := splitToken(t, admin.AccessToken); claims["role"] != models.RoleAdmin {
			t.Errorf("the seeded admin's access token carries role %v, want %q", claims["role"], models.RoleAdmin)
		}

		status, body := do(t, http.MethodGet, "/v1/me", admin.AccessToken, nil)
		if status != http.StatusOK {
			t.Fatalf("admin me: status %d, want 200 (%s)", status, body)
		}
	})
}

// seedUsers writes the two accounts the journey signs in as. The Google round
// trip that would create them needs Google, so the rows are written the way the
// callback writes them — and the administrator's role is set by the documented
// UPDATE, because no endpoint can set a role.
func seedUsers(t *testing.T, db *gorm.DB) {
	t.Helper()

	for _, email := range []string{userEmail, adminEmail} {
		err := db.Exec(`
			INSERT INTO users (id, email, email_verified, role, oauth_provider, oauth_id, created_at, updated_at)
			VALUES (?, ?, true, ?, 'google', ?, now(), now())
			ON CONFLICT (email) DO UPDATE
			SET email_verified = true,
			    role = EXCLUDED.role`,
			uuid.New(), email, models.RoleUser, "smoke-"+email).Error
		if err != nil {
			t.Fatalf("seed %s: %v", email, err)
		}
	}

	promoted := db.Exec("UPDATE users SET role = ? WHERE email = ?", models.RoleAdmin, adminEmail)
	if promoted.Error != nil {
		t.Fatalf("promote %s: %v", adminEmail, promoted.Error)
	}
	if promoted.RowsAffected != 1 {
		t.Fatalf("promote %s: %d rows, want 1", adminEmail, promoted.RowsAffected)
	}
}

// clearRateLimits drops the counters the router keeps per client address on
// /v1. They are keyed by that address, which for a test talking to itself is
// the same one in every run — so without this a second run inside the minute
// would be told it had already made its ten requests. The keys live in the
// logical Redis database the smoke service owns, and the cached profiles go
// with them so a re-run never reads a stale one.
func clearRateLimits(t *testing.T, client *redis.Client) {
	t.Helper()

	ctx := context.Background()
	for _, pattern := range []string{"rate_limit:*", "user_profile:*"} {
		keys, err := client.Keys(ctx, pattern).Result()
		if err != nil {
			t.Fatalf("list %s: %v", pattern, err)
		}
		if len(keys) > 0 {
			if err := client.Del(ctx, keys...).Err(); err != nil {
				t.Fatalf("delete %s: %v", pattern, err)
			}
		}
	}
}

// splitToken reads a token's header and payload without verifying it, which is
// what a verifier does first: the kid it finds there is what tells it which
// published key to reach for.
func splitToken(t *testing.T, tokenString string) (map[string]any, map[string]any) {
	t.Helper()

	token, _, err := jwt.NewParser().ParseUnverified(tokenString, jwt.MapClaims{})
	if err != nil {
		t.Fatalf("split %q: %v", tokenString, err)
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatalf("claims are %T, want jwt.MapClaims", token.Claims)
	}
	return token.Header, claims
}

// publicKeyFrom rebuilds the RSA public key from a JWK's n and e, the way any
// verifier that has only the document must.
func publicKeyFrom(t *testing.T, key service.JWKSKey) *rsa.PublicKey {
	t.Helper()

	modulus, err := base64.RawURLEncoding.DecodeString(key.N)
	if err != nil {
		t.Fatalf("decode n: %v", err)
	}
	exponent, err := base64.RawURLEncoding.DecodeString(key.E)
	if err != nil {
		t.Fatalf("decode e: %v", err)
	}

	return &rsa.PublicKey{
		N: new(big.Int).SetBytes(modulus),
		E: int(new(big.Int).SetBytes(exponent).Int64()),
	}
}

// wantClaim asserts one claim on a decoded payload. aud arrives as a list
// because a token may name several, which is how the library renders it.
func wantClaim(t *testing.T, claims map[string]any, name, want string) {
	t.Helper()

	switch got := claims[name].(type) {
	case string:
		if got != want {
			t.Errorf("claim %s = %q, want %q", name, got, want)
		}
	case []any:
		if len(got) != 1 || got[0] != want {
			t.Errorf("claim %s = %v, want [%q]", name, got, want)
		}
	case nil:
		t.Errorf("claim %s is absent, want %q", name, want)
	default:
		t.Errorf("claim %s = %v (%T), want %q", name, got, got, want)
	}
}
