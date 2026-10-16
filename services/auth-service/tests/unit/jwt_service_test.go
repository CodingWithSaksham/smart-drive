package unit_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// The issuer and audience the test config pins. They are deliberately not the
// production defaults: a service that hard-coded those instead of reading the
// configured value would pass a test that reused them, and fails this one.
const (
	testIssuer   = "test-issuer"
	testAudience = "test-audience"
)

func setupJWTService(t *testing.T) *service.JWTService {
	cfg := &config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: 168 * time.Hour,
			Issuer:             testIssuer,
			Audience:           testAudience,
		},
	}

	jwtService, err := service.NewJWTService(cfg)
	if err != nil {
		t.Fatalf("Failed to create JWT service: %v", err)
	}

	return jwtService
}

func TestNewJWTService(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		privateKey string
		publicKey  string
		wantErr    bool
	}{
		{
			name:       "valid keys",
			privateKey: "../fixtures/rsa/private.pem",
			publicKey:  "../fixtures/rsa/public.pem",
			wantErr:    false,
		},
		{
			name:       "invalid private key path",
			privateKey: "../fixtures/rsa/nonexistent.pem",
			publicKey:  "../fixtures/rsa/public.pem",
			wantErr:    true,
		},
		{
			name:       "invalid public key path",
			privateKey: "../fixtures/rsa/private.pem",
			publicKey:  "../fixtures/rsa/nonexistent.pem",
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The issuer and audience are the constructor's other refusal, and
			// every case here is about a key: without them all three would fail
			// on the config rather than on the file the case names.
			cfg := &config.Config{
				JWT: config.JWTConfig{
					PrivateKeyPath:     tt.privateKey,
					PublicKeyPath:      tt.publicKey,
					AccessTokenExpiry:  15 * time.Minute,
					RefreshTokenExpiry: 168 * time.Hour,
					Issuer:             testIssuer,
					Audience:           testAudience,
				},
			}

			_, err := service.NewJWTService(cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewJWTService() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// keyFile writes content to a file of its own inside the test's temp directory
// and returns the path, so a malformed key can be handed to the constructor
// without touching the committed fixture pair.
func keyFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestNewJWTServiceRejectsMalformedKeys covers the ways a key file can be wrong
// without being missing. Every one of them is a startup failure, and the point
// of the assertion is which failure: a constructor that reported a read error
// for a file it opened, or fell through to a nil key, would pass a test that
// only checked for a non-nil error.
func TestNewJWTServiceRejectsMalformedKeys(t *testing.T) {
	t.Parallel()

	validPrivate, err := os.ReadFile("../fixtures/rsa/private.pem")
	if err != nil {
		t.Fatalf("read fixture private key: %v", err)
	}
	validPublic, err := os.ReadFile("../fixtures/rsa/public.pem")
	if err != nil {
		t.Fatalf("read fixture public key: %v", err)
	}

	notPEM := "this file is not PEM at all\n"

	// A well-formed PEM header around bytes that are not a key. pem.Decode
	// succeeds, so only the parser can reject it.
	badDER := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not key material")}))

	// A real, parseable public key of the wrong algorithm. x509 parses it
	// happily; only the RSA type assertion can refuse it.
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate EC key: %v", err)
	}
	ecDER, err := x509.MarshalPKIXPublicKey(&ecKey.PublicKey)
	if err != nil {
		t.Fatalf("marshal EC public key: %v", err)
	}
	ecPublic := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: ecDER}))

	// The same wrong-algorithm key, this time as a PKCS#8 private key file. The
	// parser returns it happily; only the RSA type assertion can refuse it, and
	// the row below is the one that caught the unchecked assertion panicking.
	ecPrivateDER, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatalf("marshal EC private key: %v", err)
	}
	ecPrivate := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecPrivateDER}))

	for _, tc := range []struct {
		name            string
		privateKey      string
		publicKey       string
		wantErrContains string
	}{
		{"private key that is not PEM", notPEM, string(validPublic), "failed to decode PEM block"},
		{"private key whose PEM body is not a key", badDER, string(validPublic), "failed to parse private key"},
		// The message must name the type that was found: "not RSA" alone leaves
		// the operator to guess which of their key files is the wrong one.
		{"private key that is not RSA", ecPrivate, string(validPublic), "private key is not RSA (got *ecdsa.PrivateKey)"},
		{"public key that is not PEM", string(validPrivate), notPEM, "failed to decode PEM block"},
		{"public key whose PEM body is not a key", string(validPrivate), badDER, "failed to parse public key"},
		{"public key that is not RSA", string(validPrivate), ecPublic, "not an RSA public key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// A configured issuer and audience, so the case fails on the key
			// file it names rather than on the constructor's other refusal.
			cfg := &config.Config{
				JWT: config.JWTConfig{
					PrivateKeyPath: keyFile(t, "private.pem", tc.privateKey),
					PublicKeyPath:  keyFile(t, "public.pem", tc.publicKey),
					Issuer:         testIssuer,
					Audience:       testAudience,
				},
			}

			svc, err := service.NewJWTService(cfg)
			if err == nil {
				t.Fatalf("NewJWTService() accepted a %s", tc.name)
			}
			if svc != nil {
				t.Error("NewJWTService() returned a service alongside its error")
			}
			if !strings.Contains(err.Error(), tc.wantErrContains) {
				t.Errorf("NewJWTService() error = %q, want it to say %q", err, tc.wantErrContains)
			}
		})
	}
}

func TestGenerateAccessToken(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	token, err := jwtService.GenerateAccessToken(user)
	if err != nil {
		t.Fatalf("GenerateAccessToken() error = %v", err)
	}

	if token == "" {
		t.Error("GenerateAccessToken() returned empty token")
	}

	// Token should start with standard JWT format
	if len(token) < 100 {
		t.Error("GenerateAccessToken() returned suspiciously short token")
	}
}

func TestGenerateRefreshToken(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	token, err := jwtService.GenerateRefreshToken(user)
	if err != nil {
		t.Fatalf("GenerateRefreshToken() error = %v", err)
	}

	if token == "" {
		t.Error("GenerateRefreshToken() returned empty token")
	}

	// Validate token contains refresh type
	claims, err := jwtService.ValidateToken(token)
	if err != nil {
		t.Fatalf("Failed to validate generated token: %v", err)
	}

	if claims.TokenType != "refresh" {
		t.Errorf("Token type = %v, want refresh", claims.TokenType)
	}
}

func TestValidateToken(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	accessToken, _ := jwtService.GenerateAccessToken(user)
	refreshToken, _ := jwtService.GenerateRefreshToken(user)

	tests := []struct {
		name    string
		token   string
		wantErr bool
	}{
		{
			name:    "valid access token",
			token:   accessToken,
			wantErr: false,
		},
		{
			name:    "valid refresh token",
			token:   refreshToken,
			wantErr: false,
		},
		{
			name:    "invalid token - random string",
			token:   "invalid.token.here",
			wantErr: true,
		},
		{
			name:    "empty token",
			token:   "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			claims, err := jwtService.ValidateToken(tt.token)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateToken() error = %v, wantErr %v", err, tt.wantErr)
				return
			}

			if !tt.wantErr {
				if claims.UserID != user.ID.String() {
					t.Errorf("UserID = %v, want %v", claims.UserID, user.ID.String())
				}
				if claims.TokenType != "refresh" {
					if claims.Email != user.Email {
						t.Errorf("Email = %v, want %v", claims.Email, user.Email)
					}
					if claims.EmailVerified != user.EmailVerified {
						t.Errorf("EmailVerified = %v, want %v", claims.EmailVerified, user.EmailVerified)
					}
				}

			}
		})
	}
}

// sign builds a token over raw claims with the given method and key, so a row
// below can vary exactly one thing: a claim, the algorithm, or the key.
func sign(method jwt.SigningMethod, key any, claims jwt.MapClaims) (string, error) {
	return jwt.NewWithClaims(method, claims).SignedString(key)
}

// fixtureKey loads the committed test keypair — the key the service under test
// trusts. Anything signed by another key has to be refused, so the second key
// the rows use is generated in-process rather than committed: the fixture is the
// only private key that may live on disk.
func fixtureKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	pemBytes, err := os.ReadFile("../fixtures/rsa/private.pem")
	if err != nil {
		t.Fatalf("read the fixture key: %v", err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("the fixture key is not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("parse the fixture key: %v", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		t.Fatalf("the fixture key is %T, want RSA", parsed)
	}
	return key
}

// TestValidateTokenRejections drives each way a token can fail on its own, so
// that none of the refusals is carried by another: a token for the wrong
// audience has to be refused even though it is signed by the right key and
// expires in the future, and so has one with no sub, an unexpected algorithm or
// a stranger's signature. The first row is the control — the same claim set,
// unvaried, accepted — without which a validator that refused everything would
// pass this test.
func TestValidateTokenRejections(t *testing.T) {
	t.Parallel()

	jwtService := setupJWTService(t)
	userID := uuid.New().String()
	fixture := fixtureKey(t)

	stranger, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key the service does not trust: %v", err)
	}

	// claims is a well-formed claim set; every row below varies one entry of it.
	claims := func() jwt.MapClaims {
		now := time.Now()
		return jwt.MapClaims{
			"sub":     userID,
			"user_id": userID,
			"iss":     testIssuer,
			"aud":     testAudience,
			"iat":     now.Unix(),
			"exp":     now.Add(time.Hour).Unix(),
		}
	}
	vary := func(claim string, value any) func() (string, error) {
		return func() (string, error) {
			varied := claims()
			varied[claim] = value
			return sign(jwt.SigningMethodRS256, fixture, varied)
		}
	}
	without := func(claim string) func() (string, error) {
		return func() (string, error) {
			pruned := claims()
			delete(pruned, claim)
			return sign(jwt.SigningMethodRS256, fixture, pruned)
		}
	}

	for _, tc := range []struct {
		name    string
		build   func() (string, error)
		wantErr bool
	}{
		{
			name:  "well-formed token (the control)",
			build: func() (string, error) { return sign(jwt.SigningMethodRS256, fixture, claims()) },
		},
		{
			name:    "expired",
			build:   vary("exp", time.Now().Add(-time.Minute).Unix()),
			wantErr: true,
		},
		{
			name:    "no exp",
			build:   without("exp"),
			wantErr: true,
		},
		{
			name:    "no sub",
			build:   without("sub"),
			wantErr: true,
		},
		{
			name:    "someone else's issuer",
			build:   vary("iss", "somebody-else"),
			wantErr: true,
		},
		{
			name:    "no issuer",
			build:   without("iss"),
			wantErr: true,
		},
		{
			name:    "someone else's audience",
			build:   vary("aud", "somewhere-else"),
			wantErr: true,
		},
		{
			name:    "no audience",
			build:   without("aud"),
			wantErr: true,
		},
		{
			name:    "signed with a key the service does not trust",
			build:   func() (string, error) { return sign(jwt.SigningMethodRS256, stranger, claims()) },
			wantErr: true,
		},
		{
			// RS512 is the one the old method check let through: it asserted the
			// signer was "some RSA method", which is not what the contract says.
			name:    "RS512 rather than RS256",
			build:   func() (string, error) { return sign(jwt.SigningMethodRS512, fixture, claims()) },
			wantErr: true,
		},
		{
			name:    "HS256, an algorithm this service never signs with",
			build:   func() (string, error) { return sign(jwt.SigningMethodHS256, []byte("not-the-fixture-key"), claims()) },
			wantErr: true,
		},
		{
			name:    "malformed",
			build:   func() (string, error) { return "not.a.token", nil },
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tokenString, err := tc.build()
			if err != nil {
				t.Fatalf("build token: %v", err)
			}

			parsed, err := jwtService.ValidateToken(tokenString)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateToken() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr && parsed.UserID != userID {
				t.Errorf("ValidateToken() UserID = %q, want %q", parsed.UserID, userID)
			}
		})
	}
}

func TestTokenClaims(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	accessToken, _ := jwtService.GenerateAccessToken(user)
	claims, err := jwtService.ValidateToken(accessToken)
	if err != nil {
		t.Fatalf("Failed to validate token: %v", err)
	}

	// Check all required claims
	if claims.UserID == "" {
		t.Error("Missing UserID claim")
	}
	if claims.Email == "" {
		t.Error("Missing Email claim")
	}
	if claims.ID == "" {
		t.Error("Missing JTI claim")
	}
	if claims.IssuedAt == nil {
		t.Error("Missing IssuedAt claim")
	}
	if claims.ExpiresAt == nil {
		t.Error("Missing ExpiresAt claim")
	}

	// Check expiry is in future
	if claims.ExpiresAt.Before(time.Now()) {
		t.Error("Token already expired")
	}

	// Check issued at is in past
	if claims.IssuedAt.After(time.Now()) {
		t.Error("Token issued in future")
	}
}

// tokenClaims is a token payload read the way a consumer reads it: the raw claim
// map, without validating the signature. What a token carries is a cross-service
// contract — event-service reads sub and type — so it is asserted from the token
// itself rather than from whichever claims the validator is willing to hand back.
type tokenClaims map[string]any

func decodeToken(t *testing.T, tokenString string) tokenClaims {
	t.Helper()

	token, _, err := jwt.NewParser().ParseUnverified(tokenString, jwt.MapClaims{})
	if err != nil {
		t.Fatalf("ParseUnverified() error = %v", err)
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatalf("claims = %T, want jwt.MapClaims", token.Claims)
	}
	return tokenClaims(claims)
}

// claimValue reads a string claim. A claim that was renamed or retagged reads as
// absent, so absence is a failure here and not a zero value to assert against.
func (c tokenClaims) claimValue(t *testing.T, name string) string {
	t.Helper()

	value, ok := c[name]
	if !ok {
		t.Fatalf("the token carries no %q claim: %v", name, c)
	}
	s, ok := value.(string)
	if !ok {
		t.Fatalf("%s = %v (%T), want a string", name, value, value)
	}
	return s
}

// audience reads aud, which the JWT spec allows as a bare string or a list.
func (c tokenClaims) audience(t *testing.T) []string {
	t.Helper()

	value, ok := c["aud"]
	if !ok {
		t.Fatalf("the token carries no aud claim: %v", c)
	}
	switch value := value.(type) {
	case string:
		return []string{value}
	case []any:
		var out []string
		for _, entry := range value {
			s, ok := entry.(string)
			if !ok {
				t.Fatalf("aud contains %v (%T), want strings only", entry, entry)
			}
			out = append(out, s)
		}
		return out
	}
	t.Fatalf("aud = %v (%T), want a string or a list of strings", value, value)
	return nil
}

// numericDate reads a NumericDate claim (iat, exp, nbf) as a time, failing when
// the claim is absent or is not a number.
func (c tokenClaims) numericDate(t *testing.T, name string) time.Time {
	t.Helper()

	value, ok := c[name]
	if !ok {
		t.Fatalf("the token carries no %q claim: %v", name, c)
	}
	seconds, ok := value.(float64)
	if !ok {
		t.Fatalf("%s = %v (%T), want a numeric date", name, value, value)
	}
	return time.Unix(int64(seconds), 0)
}

// TestTokensCarryTheContractClaims holds both token types to the claim set the
// cross-service contract states: who signed it, who it is for, which user it is
// for — under both names, sub and the explicit user_id — and how long it lasts.
// The lifetime is asserted as the configured span rather than as a pair of
// timestamps, so a token minted with the wrong expiry fails here.
func TestTokensCarryTheContractClaims(t *testing.T) {
	t.Parallel()

	jwtService := setupJWTService(t)
	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	for _, tc := range []struct {
		name       string
		generate   func(*models.User) (string, error)
		wantType   string
		wantExpiry time.Duration
	}{
		{"access token", jwtService.GenerateAccessToken, "", 15 * time.Minute},
		{"refresh token", jwtService.GenerateRefreshToken, "refresh", 168 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tokenString, err := tc.generate(user)
			if err != nil {
				t.Fatalf("token generation error = %v", err)
			}
			token := decodeToken(t, tokenString)

			// sub keeps its value and its name: event-service reads it as the
			// user id, and every token it already accepts carries it.
			if got := token.claimValue(t, "sub"); got != user.ID.String() {
				t.Errorf("sub = %q, want %q", got, user.ID.String())
			}
			if got := token.claimValue(t, "user_id"); got != user.ID.String() {
				t.Errorf("user_id = %q, want %q (the UUID sub carries)", got, user.ID.String())
			}
			if got := token.claimValue(t, "iss"); got != testIssuer {
				t.Errorf("iss = %q, want %q (the configured issuer)", got, testIssuer)
			}
			if aud := token.audience(t); !slices.Contains(aud, testAudience) {
				t.Errorf("aud = %v, want it to contain %q (the configured audience)", aud, testAudience)
			}

			issuedAt := token.numericDate(t, "iat")
			expiresAt := token.numericDate(t, "exp")
			if got := expiresAt.Sub(issuedAt).Round(time.Second); got != tc.wantExpiry {
				t.Errorf("exp - iat = %v, want %v", got, tc.wantExpiry)
			}

			// type is load-bearing for event-service, which refuses anything that
			// is not exactly "refresh" where a refresh token is expected — and an
			// access token that grew one would be refused where an access token is.
			got, _ := token["type"].(string)
			if got != tc.wantType {
				t.Errorf("type = %q, want %q", got, tc.wantType)
			}
		})
	}
}

func TestGetJWKS(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	jwks, err := jwtService.GetJWKS()
	if err != nil {
		t.Fatalf("GetJWKS() error = %v", err)
	}

	if len(jwks.Keys) == 0 {
		t.Error("GetJWKS() returned no keys")
	}

	key := jwks.Keys[0]
	if key.Kty != "RSA" {
		t.Errorf("Key type = %v, want RSA", key.Kty)
	}
	if key.Use != "sig" {
		t.Errorf("Key use = %v, want sig", key.Use)
	}
	if key.Alg != "RS256" {
		t.Errorf("Key alg = %v, want RS256", key.Alg)
	}
	if key.Kid == "" {
		t.Error("Missing Key ID")
	}
	if key.N == "" {
		t.Error("Missing N parameter")
	}
	if key.E == "" {
		t.Error("Missing E parameter")
	}
}

// TestTokenHeadersMatchPublishedJWKS pins the contract the by-id verification
// path depends on: every token this service signs carries the same kid it
// publishes in its JWKS, so a verifier can select the signing key by id
// instead of falling back to "the only cached key" (which breaks on rotation).
func TestTokenHeadersMatchPublishedJWKS(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	jwks, err := jwtService.GetJWKS()
	if err != nil {
		t.Fatalf("GetJWKS() error = %v", err)
	}
	if len(jwks.Keys) == 0 {
		t.Fatal("GetJWKS() returned no keys")
	}
	publishedKID := jwks.Keys[0].Kid
	if publishedKID == "" {
		t.Fatal("GetJWKS() published an empty kid")
	}

	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	generators := map[string]func(*models.User) (string, error){
		"access token":  jwtService.GenerateAccessToken,
		"refresh token": jwtService.GenerateRefreshToken,
	}

	for name, generate := range generators {
		t.Run(name, func(t *testing.T) {
			tokenString, err := generate(user)
			if err != nil {
				t.Fatalf("token generation error = %v", err)
			}

			token, _, err := jwt.NewParser().ParseUnverified(tokenString, jwt.MapClaims{})
			if err != nil {
				t.Fatalf("ParseUnverified() error = %v", err)
			}

			kid, ok := token.Header["kid"].(string)
			if !ok || kid == "" {
				t.Fatalf("token header kid = %v, want non-empty string", token.Header["kid"])
			}
			if kid != publishedKID {
				t.Errorf("token header kid = %q, want %q (the kid GetJWKS publishes)", kid, publishedKID)
			}
			if alg := token.Method.Alg(); alg != "RS256" {
				t.Errorf("token header alg = %q, want RS256", alg)
			}
		})
	}
}

func TestTokenUniqueness(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	user := &models.User{
		ID:            uuid.New(),
		Email:         "test@example.com",
		EmailVerified: true,
	}

	// Generate multiple tokens
	token1, _ := jwtService.GenerateAccessToken(user)
	time.Sleep(time.Millisecond) // Ensure different timestamps
	token2, _ := jwtService.GenerateAccessToken(user)
	token3, _ := jwtService.GenerateAccessToken(user)

	// All tokens should be different (different JTI and timestamp)
	if token1 == token2 {
		t.Error("Generated identical tokens")
	}
	if token2 == token3 {
		t.Error("Generated identical tokens")
	}
	if token1 == token3 {
		t.Error("Generated identical tokens")
	}

	// All tokens should have unique JTI
	claims1, _ := jwtService.ValidateToken(token1)
	claims2, _ := jwtService.ValidateToken(token2)
	claims3, _ := jwtService.ValidateToken(token3)

	if claims1.ID == claims2.ID {
		t.Error("Tokens have same JTI")
	}
	if claims2.ID == claims3.ID {
		t.Error("Tokens have same JTI")
	}
}

func TestGetAccessTokenExpiry(t *testing.T) {
	t.Parallel()
	jwtService := setupJWTService(t)

	expiry := jwtService.GetAccessTokenExpiry()
	expected := 15 * time.Minute

	if expiry != expected {
		t.Errorf("GetAccessTokenExpiry() = %v, want %v", expiry, expected)
	}
}
