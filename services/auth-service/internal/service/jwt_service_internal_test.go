package service

import (
	"crypto/rand"
	"crypto/rsa"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// This file holds the two things about a JWTService that are not observable
// from outside the package: the key id, which is worked out once at
// construction, and the single place the two spellings of the user id are
// written from. What a minted token carries is asserted in tests/unit, against
// the token and not against the service.

// internalJWTConfig is the configuration every service in this file is built
// from: the committed fixture pair with a valid issuer and audience.
func internalJWTConfig() *config.Config {
	return &config.Config{JWT: config.JWTConfig{
		PrivateKeyPath:     "../../tests/fixtures/rsa/private.pem",
		PublicKeyPath:      "../../tests/fixtures/rsa/public.pem",
		AccessTokenExpiry:  15 * time.Minute,
		RefreshTokenExpiry: time.Hour,
		Issuer:             "test-issuer",
		Audience:           "test-audience",
	}}
}

func internalJWTService(t *testing.T) *JWTService {
	t.Helper()

	svc, err := NewJWTService(internalJWTConfig())
	if err != nil {
		t.Fatalf("NewJWTService() error = %v", err)
	}
	return svc
}

// TestNewJWTServiceRefusesAnEmptyIssuerOrAudience is the reachable half of the
// guard config.validate() carries. validate() is only reached through Load(),
// and getEnv treats a set-but-empty variable as unset — so the constructor is
// where a config with an empty audience actually arrives: an embedder, or a
// test, building the struct by hand.
//
// What it prevents is a service that mints tokens its own validator refuses.
// The empty audience is written into every token as aud:[""], the parser reads
// a single empty audience as a missing one, and /v1/me and /v1/refresh then
// answer 401 to tokens this very process signed — while login answers 200, so
// nothing looks broken until a request is made.
//
// The last row is the control: a valid pair must still be accepted, so the two
// refusals cannot pass by the constructor refusing every config.
func TestNewJWTServiceRefusesAnEmptyIssuerOrAudience(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		apply   func(*config.Config)
		wantErr bool
	}{
		{"JWT_ISSUER", func(c *config.Config) { c.JWT.Issuer = "" }, true},
		{"JWT_AUDIENCE", func(c *config.Config) { c.JWT.Audience = "" }, true},
		{"valid issuer and audience", func(*config.Config) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := internalJWTConfig()
			tc.apply(cfg)

			svc, err := NewJWTService(cfg)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("NewJWTService() error = %v with an issuer and audience set, want the service", err)
				}
				if svc == nil {
					t.Fatal("NewJWTService() returned no service and no error")
				}
				return
			}
			if err == nil {
				t.Fatalf("NewJWTService() accepted an empty %s and returned a service that mints tokens its own validator refuses", tc.name)
			}
			if svc != nil {
				t.Errorf("NewJWTService() returned a service alongside the error")
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Errorf("NewJWTService() error = %q, want it to name %s", err, tc.name)
			}
		})
	}
}

// jwksKid reads back the id the service publishes, failing on an empty one so a
// comparison below cannot pass by comparing two empty strings.
func jwksKid(t *testing.T, svc *JWTService) string {
	t.Helper()

	jwks, err := svc.GetJWKS()
	if err != nil {
		t.Fatalf("GetJWKS() error = %v", err)
	}
	if len(jwks.Keys) != 1 {
		t.Fatalf("GetJWKS() published %d keys, want 1", len(jwks.Keys))
	}
	if jwks.Keys[0].Kid == "" {
		t.Fatal("GetJWKS() published an empty kid")
	}
	return jwks.Keys[0].Kid
}

// TestKeyIDNamesTheKeyTheConstructorLoaded pins that the id is worked out once,
// at construction, rather than on every mint and every JWKS fetch — a full
// PKIX marshal, SHA-256 and base64 for a value that cannot change while the
// process runs, on the path of every token issue, validation and refresh.
//
// Replacing the key the service holds is what makes the difference visible: an
// id computed per read follows the new key, and a cached one does not. That is
// the only way to observe the caching from outside, and it is also the honest
// statement of the property — the id names the key this process started with,
// so a rotated key file is a restart, not a running change.
func TestKeyIDNamesTheKeyTheConstructorLoaded(t *testing.T) {
	t.Parallel()

	svc := internalJWTService(t)
	published := jwksKid(t, svc)

	rotated, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a replacement key: %v", err)
	}
	svc.privateKey = rotated
	svc.publicKey = &rotated.PublicKey

	if got := jwksKid(t, svc); got != published {
		t.Errorf("GetJWKS() kid = %q after the key was replaced, want %q — the id is being recomputed per read instead of once at construction", got, published)
	}

	user := &models.User{ID: uuid.New(), Email: "test@example.com", EmailVerified: true}
	tokenString, err := svc.GenerateAccessToken(user)
	if err != nil {
		t.Fatalf("GenerateAccessToken() error = %v", err)
	}

	token, _, err := jwt.NewParser().ParseUnverified(tokenString, jwt.MapClaims{})
	if err != nil {
		t.Fatalf("ParseUnverified() error = %v", err)
	}
	if kid := token.Header["kid"]; kid != published {
		t.Errorf("token header kid = %v, want %q — the mint recomputes the id the JWKS publishes instead of reusing it", kid, published)
	}
}

// TestUserIDIsWrittenFromOnePlace pins the invariant the two claim names rest
// on: `sub` (which event-service reads as the user id) and the explicit
// `user_id` are written from one value, in one function, so a token cannot
// carry two spellings that disagree. The token-level half of the same contract
// is TestTokensCarryTheContractClaims in tests/unit.
func TestUserIDIsWrittenFromOnePlace(t *testing.T) {
	t.Parallel()

	id := uuid.New()

	var claims Claims
	claims.setSubject(id)

	if claims.UserID != id.String() {
		t.Errorf("sub = %q, want %q", claims.UserID, id.String())
	}
	if claims.UserIDClaim != id.String() {
		t.Errorf("user_id = %q, want %q", claims.UserIDClaim, id.String())
	}
}
