package service

import (
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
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
	privateKey *rsa.PrivateKey
	publicKey  *rsa.PublicKey
	// keyID names publicKey above: it is what the JWKS publishes and what every
	// token stamps in its header. It cannot change while the process runs, so it
	// is worked out once, in the constructor — it is on the path of every login,
	// OTP verification and refresh, and deriving it is a PKIX marshal, a SHA-256
	// and a base64 encode.
	keyID              string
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

// setSubject writes the user id under both names the contract carries it under:
// `sub`, which event-service reads as the user id, and the explicit `user_id`
// issue #52 asks for. Both are set from one value in one place, so a token
// cannot be minted carrying two spellings that disagree — the drift a second
// hand-written assignment at a second mint site would produce.
func (c *Claims) setSubject(id uuid.UUID) {
	c.UserID = id.String()
	c.UserIDClaim = id.String()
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
	// Checked here as well as in config.validate(), because validate() is only
	// reachable through Load() and Load() cannot produce either of these empty:
	// getEnv reads a set-but-empty variable as unset. The constructor is where a
	// hand-built config actually arrives — an embedder, or a test — and an empty
	// audience is the one that breaks silently: it is written into every token
	// as aud:[""], the parser reads a single empty audience as a missing one, so
	// the service refuses tokens it signed itself while login still answers 200.
	// An empty issuer is quieter still, since jwt.WithIssuer("") stops requiring
	// an issuer at all.
	if cfg.JWT.Issuer == "" {
		return nil, errors.New("JWT_ISSUER must not be empty")
	}
	if cfg.JWT.Audience == "" {
		return nil, errors.New("JWT_AUDIENCE must not be empty")
	}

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
		keyID:              keyIDFor(publicKey),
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
	claims.setSubject(user.ID)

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
		TokenType: "refresh",
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    s.issuer,
			Audience:  jwt.ClaimStrings{s.audience},
			ExpiresAt: jwt.NewNumericDate(now.Add(s.refreshTokenExpiry)),
			IssuedAt:  jwt.NewNumericDate(now),
			ID:        uuid.New().String(),
		},
	}
	claims.setSubject(user.ID)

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

	jwks := &JWKS{
		Keys: []JWKSKey{
			{
				Kty: "RSA",
				Use: "sig",
				Kid: s.keyID,
				Alg: "RS256",
				N:   n,
				E:   e,
			},
		},
	}

	return jwks, nil
}

func keyIDFor(publicKey *rsa.PublicKey) string {
	pubKeyBytes, _ := x509.MarshalPKIXPublicKey(publicKey)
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
