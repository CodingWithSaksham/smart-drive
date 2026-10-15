package service

import (
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

type JWTService struct {
	privateKey         *rsa.PrivateKey
	publicKey          *rsa.PublicKey
	accessTokenExpiry  time.Duration
	refreshTokenExpiry time.Duration
	issuer             string
	audience           string
}

// Claims is the token payload. UserID carries `sub`, which event-service reads
// as the user id; UserIDClaim repeats the same UUID under an explicit `user_id`,
// the name a consumer that does not want to know about `sub` reads instead.
//
// iss and aud are not fields here: they live on RegisteredClaims, because the
// parser's own validators read them through the Claims interface, and a field
// shadowing them would be the one encoding/json fills while the interface
// methods keep reading the empty embedded one.
type Claims struct {
	UserID        string `json:"sub"`
	UserIDClaim   string `json:"user_id"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	// Role is the account's role, copied from the row when the token is signed.
	// It is written on access tokens only: a refresh token is not used for
	// authorization, so it carries no role (and the validator below must not
	// require one, or every refresh token would fail). Absent reads as an
	// ordinary user at every verifier.
	Role      string `json:"role,omitempty"`
	TokenType string `json:"type,omitempty"`
	jwt.RegisteredClaims
}

type JWKSKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type JWKS struct {
	Keys []JWKSKey `json:"keys"`
}

/*
Create new JWT service

Args:

	cfg (*config.Config): Application configuration

Returns:

	*JWTService: Initialized JWT service
	error: Key loading error if failed

Loads RSA private and public keys from filesystem
*/
func NewJWTService(cfg *config.Config) (*JWTService, error) {
	privateKey, err := loadPrivateKey(cfg.JWT.PrivateKeyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load private key: %w", err)
	}

	publicKey, err := loadPublicKey(cfg.JWT.PublicKeyPath)
	if err != nil {
		return nil, fmt.Errorf("failed to load public key: %w", err)
	}

	return &JWTService{
		privateKey:         privateKey,
		publicKey:          publicKey,
		accessTokenExpiry:  cfg.JWT.AccessTokenExpiry,
		refreshTokenExpiry: cfg.JWT.RefreshTokenExpiry,
		issuer:             cfg.JWT.Issuer,
		audience:           cfg.JWT.Audience,
	}, nil
}

/*
Generate access token for user

Args:

	user (*models.User): User object

Returns:

	string: JWT access token
	error: Token generation error if failed
*/
func (s *JWTService) GenerateAccessToken(user *models.User) (string, error) {
	now := time.Now()
	claims := Claims{
		UserID:        user.ID.String(),
		UserIDClaim:   user.ID.String(),
		Email:         user.Email,
		EmailVerified: user.EmailVerified,
		Role:          accessTokenRole(user.Role),
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Audience:  jwt.ClaimStrings{s.audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(s.accessTokenExpiry)),
			IssuedAt:  jwt.NewNumericDate(now),
			ID:        uuid.New().String(),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	// Stamp the key id the JWKS publishes, so a verifier selects the key by id
	// instead of falling back to "the only cached key".
	token.Header["kid"] = s.generateKeyID()
	signedToken, err := token.SignedString(s.privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign access token: %w", err)
	}

	return signedToken, nil
}

/*
Generate refresh token for user

Args:

	user (*models.User): User object

Returns:

	string: JWT refresh token
	error: Token generation error if failed
*/
func (s *JWTService) GenerateRefreshToken(user *models.User) (string, error) {
	now := time.Now()
	claims := Claims{
		UserID:      user.ID.String(),
		UserIDClaim: user.ID.String(),
		TokenType:   "refresh",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Audience:  jwt.ClaimStrings{s.audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(s.refreshTokenExpiry)),
			IssuedAt:  jwt.NewNumericDate(now),
			ID:        uuid.New().String(),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	// Stamp the key id the JWKS publishes, so a verifier selects the key by id
	// instead of falling back to "the only cached key".
	token.Header["kid"] = s.generateKeyID()
	signedToken, err := token.SignedString(s.privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign refresh token: %w", err)
	}

	return signedToken, nil
}

/*
accessTokenRole maps an account's role to the two values the claim may carry.

Nothing else is ever written: a value that is not exactly "admin" — an operator's
typo, a hand-edited row, the zero value an in-memory User holds because the
database applied the column's default — is written as an ordinary user, so no
verifier anywhere has to decide what an unrecognized role means. The database
refuses the third value at the point it would be written; this is the guarantee
for the ones that are already in memory.
*/
func accessTokenRole(role string) string {
	if role == models.RoleAdmin {
		return models.RoleAdmin
	}
	return models.RoleUser
}

/*
Validate and parse JWT token

Args:

	tokenString (string): JWT token string

Returns:

	*Claims: Parsed token claims
	error: Validation error if token is invalid or expired
*/
func (s *JWTService) ValidateToken(tokenString string) (*Claims, error) {
	token, err := jwt.ParseWithClaims(tokenString, &Claims{},
		// The key needs no algorithm check of its own: the parser rejects a
		// token whose alg is not the pinned RS256 before it asks for the key,
		// where the old RSA type check accepted RS256, RS384 and RS512 alike.
		func(*jwt.Token) (interface{}, error) { return s.publicKey, nil },
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithIssuer(s.issuer),
		jwt.WithAudience(s.audience),
		jwt.WithExpirationRequired(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to parse token: %w", err)
	}

	claims, ok := token.Claims.(*Claims)
	if !ok || !token.Valid {
		return nil, fmt.Errorf("invalid token")
	}

	// The library has no "subject must be present" option — WithSubject asserts a
	// value, and this subject is a per-user UUID — so the presence requirement is
	// checked here, the same shape event-service uses.
	if claims.UserID == "" {
		return nil, fmt.Errorf("invalid token: missing subject")
	}

	return claims, nil
}

/*
Get JWKS (JSON Web Key Set) for public key distribution

Returns:

	*JWKS: JWKS containing public key
	error: Key conversion error if failed

Used by token validators to verify JWT signatures without sharing private key
*/
func (s *JWTService) GetJWKS() (*JWKS, error) {
	n := base64.RawURLEncoding.EncodeToString(s.publicKey.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(s.publicKey.E)).Bytes())

	keyID := s.generateKeyID()

	jwks := &JWKS{
		Keys: []JWKSKey{
			{
				Kty: "RSA",
				Use: "sig",
				Kid: keyID,
				Alg: "RS256",
				N:   n,
				E:   e,
			},
		},
	}

	return jwks, nil
}

func (s *JWTService) generateKeyID() string {
	pubKeyBytes, _ := x509.MarshalPKIXPublicKey(s.publicKey)
	hash := sha256.Sum256(pubKeyBytes)
	return base64.RawURLEncoding.EncodeToString(hash[:8])
}

func loadPrivateKey(path string) (*rsa.PrivateKey, error) {
	keyData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read private key file: %w", err)
	}

	block, _ := pem.Decode(keyData)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block")
	}

	privateKey, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse private key: %w", err)
	}

	// ParsePKCS8PrivateKey returns whatever the file holds — ECDSA and Ed25519
	// keys parse just as happily — so the assertion is checked rather than
	// assumed. Left unchecked it panicked, which main.go cannot report as a
	// misconfiguration the way it reports this error.
	key, ok := privateKey.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("private key is not RSA (got %T)", privateKey)
	}
	return key, nil
}

func loadPublicKey(path string) (*rsa.PublicKey, error) {
	keyData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read public key file: %w", err)
	}

	block, _ := pem.Decode(keyData)
	if block == nil {
		return nil, fmt.Errorf("failed to decode PEM block")
	}

	publicKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("failed to parse public key: %w", err)
	}

	rsaPublicKey, ok := publicKey.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("not an RSA public key")
	}

	return rsaPublicKey, nil
}

/*
Get access token expiry duration

Returns:

	time.Duration: Access token expiry duration
*/
func (s *JWTService) GetAccessTokenExpiry() time.Duration {
	return s.accessTokenExpiry
}
