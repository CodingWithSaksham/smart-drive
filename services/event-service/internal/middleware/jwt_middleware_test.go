package middleware_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
)

// The key id and subject a well-formed token carries. The subject is a UUID
// because the contract addresses users the same way auth-service does.
const (
	testKeyID = "test-key-id"
	testUser  = "3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90"
)

// trustedKey is generated once for the whole package: a 2048-bit RSA key takes
// long enough that generating one per test would dominate the run.
var trustedKey *rsa.PrivateKey

func TestMain(m *testing.M) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		fmt.Fprintf(os.Stderr, "generate test RSA key: %v\n", err)
		os.Exit(1)
	}
	trustedKey = key
	os.Exit(m.Run())
}

// fakeKeyStore is a hand-written test double for interfaces.KeyStore. It is
// deliberately simple: it resolves a kid it holds, resolves the single key when
// the token carries no kid, and otherwise reports interfaces.ErrKeyNotFound.
//
// The one-key rule is NOT trusted to this fake — it is asserted against the
// real implementation in internal/service/jwks_service_test.go, which can reach
// the unexported selector.
type fakeKeyStore struct {
	keys map[string]*rsa.PublicKey
	err  error
}

func (f *fakeKeyStore) PublicKey(_ context.Context, kid string) (*rsa.PublicKey, error) {
	if f.err != nil {
		return nil, f.err
	}
	if kid == "" {
		if len(f.keys) != 1 {
			return nil, fmt.Errorf("%w: token has no kid and %d keys are cached", interfaces.ErrKeyNotFound, len(f.keys))
		}
		for _, key := range f.keys {
			return key, nil
		}
	}
	key, ok := f.keys[kid]
	if !ok {
		return nil, fmt.Errorf("%w: kid %q", interfaces.ErrKeyNotFound, kid)
	}
	return key, nil
}

// fixtureKey loads the private half of the key that the deleted sample JWKS
// published — the actual historical forgery. It is committed at
// services/auth-service/tests/fixtures/rsa/.
//
// ok is false when the file is not there. It lives in another service's tree,
// which this service's build context does not carry, so the container run has no
// copy of it.
//
// It reports that rather than skipping: a t.Skipf here would be called on the
// parent *testing.T while the table is being built, and skipping the parent skips
// every subtest — CI would print ok while asserting nothing about the auth
// boundary. The cases that need this key skip individually, and a generated
// untrusted key covers the same property whether or not the fixture exists.
func fixtureKey(t *testing.T) (*rsa.PrivateKey, bool) {
	t.Helper()

	path := filepath.Join("..", "..", "..", "auth-service", "tests", "fixtures", "rsa", "private.pem")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false
		}
		// A permission or I/O error is not "the fixture lives elsewhere".
		// Reporting it as absence would skip the case silently — which is the
		// exact failure mode this helper was rewritten to stop.
		t.Fatalf("read %s: %v", path, err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		t.Fatalf("%s holds no PEM block", path)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		t.Fatalf("%s holds a %T, want *rsa.PrivateKey", path, parsed)
	}
	return key, true
}

// generateKey returns a fresh RSA key. It costs a fraction of a second once per
// package, and it is a key no store in these tests holds.
func generateKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	return key
}

// mintedWith builds the Authorization header for a token signed by key, or an
// empty header when the key was not available — the case that needs it skips
// before the header is ever read.
func mintedWith(t *testing.T, key *rsa.PrivateKey, have bool, kid string) string {
	t.Helper()
	if !have {
		return ""
	}
	return "Bearer " + mint(t, key, kid, mapClaims(nil))
}

// mint signs claims with key, stamping kid into the header when it is non-empty.
// An empty kid reproduces the tokens auth-service issued before it learned to
// stamp one.
func mint(t *testing.T, key *rsa.PrivateKey, kid string, claims jwt.Claims) string {
	t.Helper()

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	signed, err := token.SignedString(key)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	return signed
}

// accessClaims is the payload auth-service's own Claims struct produces for an
// access token, built through the same type the middleware parses into — so a
// drift in that struct's json tags shows up here rather than in production.
func accessClaims(t *testing.T) *middleware.Claims {
	t.Helper()

	now := time.Now()
	return &middleware.Claims{
		UserID: testUser,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute)),
			IssuedAt:  jwt.NewNumericDate(now),
		},
	}
}

// mapClaims builds a raw payload, used for the hostile cases: an attacker
// controls the token's bytes, not a Go struct, so the tests that probe claim
// handling should not go through one either.
func mapClaims(overrides map[string]any) jwt.MapClaims {
	now := time.Now()
	claims := jwt.MapClaims{
		"sub":   testUser,
		"email": "user@example.com",
		"exp":   now.Add(15 * time.Minute).Unix(),
		"iat":   now.Unix(),
	}
	for key, value := range overrides {
		if value == nil {
			delete(claims, key)
			continue
		}
		claims[key] = value
	}
	return claims
}

// newTestApp mounts the middleware under test on the route group the service
// actually uses. The probe echoes whatever the middleware recorded, which is how
// the tests assert what a handler can attribute an action to.
func newTestApp(store interfaces.KeyStore) *fiber.App {
	app := fiber.New()

	api := app.Group("/v1")
	api.Use(middleware.JWT(store))
	api.Get("/", func(c fiber.Ctx) error {
		userID, _ := c.Locals("user_id").(string)
		// is_admin is echoed as well as recorded: the decision is a bool the
		// middleware makes, and a handler never sees the claim that produced it.
		admin, _ := c.Locals("is_admin").(bool)
		return c.JSON(fiber.Map{"user_id": userID, "is_admin": admin})
	})

	return app
}

// get drives one request through the app and returns the status plus the
// decoded body. A body that is not JSON decodes to nil, which lets a case
// assert on the status alone.
func get(t *testing.T, app *fiber.App, authorization string) (int, map[string]any) {
	t.Helper()

	req := httptest.NewRequest(http.MethodGet, "/v1/", nil)
	if authorization != "" {
		req.Header.Set(fiber.HeaderAuthorization, authorization)
	}

	resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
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

// trustedStore holds exactly the key the service is meant to trust, under the
// kid that key is published with.
func trustedStore() *fakeKeyStore {
	return &fakeKeyStore{keys: map[string]*rsa.PublicKey{testKeyID: &trustedKey.PublicKey}}
}

func TestJWTMiddlewareRejectsBadCredentials(t *testing.T) {
	hs256Confusion := func(t *testing.T) string {
		t.Helper()
		// The classic algorithm-confusion attempt: sign HS256 using the public
		// key's DER bytes as the HMAC secret, betting the verifier will hand the
		// RSA public key to whatever method the header names.
		der, err := x509.MarshalPKIXPublicKey(&trustedKey.PublicKey)
		if err != nil {
			t.Fatalf("marshal public key: %v", err)
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, mapClaims(nil))
		token.Header["kid"] = testKeyID
		signed, err := token.SignedString(der)
		if err != nil {
			t.Fatalf("sign HS256 token: %v", err)
		}
		return signed
	}

	algNone := func(t *testing.T) string {
		t.Helper()
		token := jwt.NewWithClaims(jwt.SigningMethodNone, mapClaims(nil))
		token.Header["kid"] = testKeyID
		signed, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("sign none token: %v", err)
		}
		return signed
	}

	// The historical key when this tree can see it, and a freshly generated key
	// the store does not hold when it cannot. The generated one covers the same
	// property — a signature this service must refuse — so the suite asserts it
	// whether or not the fixture is reachable.
	fixture, haveFixture := fixtureKey(t)
	untrusted := generateKey(t)

	tests := []struct {
		name       string
		store      interfaces.KeyStore
		authHeader string
		wantStatus int
		wantError  string
		// requiresFixture marks the cases that assert against the specific key
		// this branch deleted rather than against the property. They skip
		// individually; skipping the parent would take the whole suite with it.
		requiresFixture bool
		// noHeader marks the one case whose subject is the absent header.
		noHeader bool
	}{
		{
			name:       "no Authorization header",
			store:      trustedStore(),
			authHeader: "",
			noHeader:   true,
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "scheme is not Bearer",
			store:      trustedStore(),
			authHeader: "Basic dXNlcjpwYXNz",
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "bearer value is not a JWS",
			store:      trustedStore(),
			authHeader: "Bearer not-a-jwt",
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "expired token",
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, testKeyID, mapClaims(map[string]any{"exp": time.Now().Add(-time.Hour).Unix()})),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "token carries no exp claim",
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, testKeyID, mapClaims(map[string]any{"exp": nil})),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "HS256 signed with the public key bytes",
			store:      trustedStore(),
			authHeader: "Bearer " + hs256Confusion(t),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "alg none",
			store:      trustedStore(),
			authHeader: "Bearer " + algNone(t),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "refresh token presented as an access token",
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, testKeyID, mapClaims(map[string]any{"type": "refresh"})),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "token carries no subject",
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, testKeyID, mapClaims(map[string]any{"sub": nil})),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name: "signed by a key the store does not hold",
			// The store trusts one key, so a token signed by another cannot
			// verify, however well formed it is.
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, untrusted, testKeyID, mapClaims(nil)),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:            "signed by the removed sample key",
			requiresFixture: true,
			// The store trusts the real key only, so a token signed by the key
			// the deleted sample JWKS published cannot verify.
			store:      trustedStore(),
			authHeader: mintedWith(t, fixture, haveFixture, "smartdrive-dev-2026"),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:            "signed by the removed sample key, no kid, one key cached",
			requiresFixture: true,
			// The forgery the single-cached-key fallback would have let through
			// if the signature were not checked against that key.
			store:      trustedStore(),
			authHeader: mintedWith(t, fixture, haveFixture, ""),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name:       "kid is not in the cached set",
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, "some-other-kid", mapClaims(nil)),
			wantStatus: http.StatusUnauthorized,
			wantError:  "unauthorized",
		},
		{
			name: "key store is unreachable",
			// A dependency failure is not a bad credential: answering 401 would
			// send the client off to re-authenticate against a broken service.
			store:      &fakeKeyStore{err: errors.New("dial tcp 127.0.0.1:6379: connect: connection refused")},
			authHeader: "Bearer " + mint(t, trustedKey, testKeyID, mapClaims(nil)),
			wantStatus: http.StatusServiceUnavailable,
			wantError:  "service_unavailable",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.requiresFixture && !haveFixture {
				t.Skip("the sample key's fixture lives in auth-service's tree, which this build context does not carry")
			}
			// A case that reached here with no header would be asserting against
			// a missing-token rejection, and pass while proving nothing about
			// signatures.
			if test.authHeader == "" && !test.noHeader {
				t.Fatal("this case carries no Authorization header, so it would pass as a missing-token rejection")
			}

			status, body := get(t, newTestApp(test.store), test.authHeader)

			if status != test.wantStatus {
				t.Fatalf("status = %d, want %d (body %v)", status, test.wantStatus, body)
			}
			if got := body["error"]; got != test.wantError {
				t.Errorf("error = %v, want %q (body %v)", got, test.wantError, body)
			}
		})
	}
}

func TestJWTMiddlewareAcceptsValidTokens(t *testing.T) {
	tests := []struct {
		name       string
		store      interfaces.KeyStore
		authHeader string
	}{
		{
			name:       "access token with the published kid",
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, testKeyID, accessClaims(t)),
		},
		{
			name: "access token with no kid while exactly one key is cached",
			// Tokens minted before auth-service stamped a kid still verify, and
			// the spec has the verifier fall back to the only key it holds.
			store:      trustedStore(),
			authHeader: "Bearer " + mint(t, trustedKey, "", accessClaims(t)),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status, body := get(t, newTestApp(test.store), test.authHeader)

			if status != http.StatusOK {
				t.Fatalf("status = %d, want %d (body %v)", status, http.StatusOK, body)
			}
			// The subject has to reach the handler: every decision the pipeline
			// makes about who is calling keys off it. Reading claims.Subject
			// instead of claims.UserID yields an empty string here, because the
			// embedded RegisteredClaims field is shadowed by the UserID field.
			if got := body["user_id"]; got != testUser {
				t.Errorf("handler saw user_id = %v, want %q", got, testUser)
			}
		})
	}
}

// TestJWTMiddlewareRecordsTheRole holds the reader side of the RBAC contract:
// what reaches a handler is a decision, not the claim that produced it, and the
// only value that makes it true is auth-service's administrator string.
func TestJWTMiddlewareRecordsTheRole(t *testing.T) {
	tests := []struct {
		name string
		// role is written into a raw payload rather than the Claims struct, so a
		// token carrying a shape auth-service would never mint is exercised too.
		// A nil leaves the claim out entirely, which is what a token issued
		// before the claim existed, or a refresh token, actually looks like.
		role any
		want bool
	}{
		{name: "an administrator", role: "admin", want: true},
		{name: "an ordinary user", role: "user", want: false},
		{name: "no role claim at all", role: nil, want: false},
		{name: "a value that is not exactly admin", role: "Admin", want: false},
		{name: "a role that does not exist", role: "superuser", want: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			claims := mapClaims(nil)
			if test.role != nil {
				claims["role"] = test.role
			}

			status, body := get(t, newTestApp(trustedStore()), "Bearer "+mint(t, trustedKey, testKeyID, claims))

			if status != http.StatusOK {
				t.Fatalf("status = %d, want %d (body %v)", status, http.StatusOK, body)
			}
			// The three non-admin cases are the point. Failing closed costs an
			// administrator one refusal; failing open costs the platform its
			// only authorization boundary, so anything that is not exactly the
			// administrator string has to land on false rather than on an error
			// a caller could turn into a different outcome.
			if got := body["is_admin"]; got != test.want {
				t.Errorf("handler saw is_admin = %v, want %v (role %v)", got, test.want, test.role)
			}
		})
	}
}
