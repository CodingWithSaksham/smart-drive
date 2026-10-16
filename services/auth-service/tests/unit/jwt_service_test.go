package unit_test

import (
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func setupJWTService(t *testing.T) *service.JWTService {
	cfg := &config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: 168 * time.Hour,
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
			cfg := &config.Config{
				JWT: config.JWTConfig{
					PrivateKeyPath:     tt.privateKey,
					PublicKeyPath:      tt.publicKey,
					AccessTokenExpiry:  15 * time.Minute,
					RefreshTokenExpiry: 168 * time.Hour,
				},
			}

			_, err := service.NewJWTService(cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewJWTService() error = %v, wantErr %v", err, tt.wantErr)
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
