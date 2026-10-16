package service

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type AuthService struct {
	userRepo     *repository.UserRepository
	tokenRepo    *repository.TokenRepository
	jwtService   *JWTService
	emailService EmailSender
	oauthService *OAuthService
	redisClient  *redis.Client
}

const (
	otpPrefix        = "otp:"
	otpAttemptPrefix = "otp_attempt:"
	otpExpiry        = 5 * time.Minute
	maxOTPAttempts   = 3
	otpAttemptWindow = 15 * time.Minute

	// OAuth callbacks hand the frontend a single-use code instead of the token
	// pair, so tokens never appear in a URL. The code lives just long enough
	// for the browser to land on the callback page and POST it back.
	oauthExchangeCodePrefix = "oauth_code:"
	oauthExchangeCodeExpiry = 60 * time.Second
)

// oauthExchangePayload is what an exchange code resolves to in Redis. The
// tokens never leave the server until the browser proves, via the binding, that
// it is the one the code was issued to.
type oauthExchangePayload struct {
	BindingHash string               `json:"binding_hash"`
	Tokens      *models.AuthResponse `json:"tokens"`
}

/*
Create new auth service

Args:

	userRepo (*repository.UserRepository): User repository
	tokenRepo (*repository.TokenRepository): Token repository
	jwtService (*JWTService): JWT service
	emailService (*EmailService): Email service
	oauthService (*OAuthService): OAuth service
	redisClient (*redis.Client): Redis client

Returns:

	*AuthService: Initialized auth service
*/
func NewAuthService(
	userRepo *repository.UserRepository,
	tokenRepo *repository.TokenRepository,
	jwtService *JWTService,
	emailService EmailSender,
	oauthService *OAuthService,
	redisClient *redis.Client,
) *AuthService {
	return &AuthService{
		userRepo:     userRepo,
		tokenRepo:    tokenRepo,
		jwtService:   jwtService,
		emailService: emailService,
		oauthService: oauthService,
		redisClient:  redisClient,
	}
}

/*
Register new user with email/password (sends OTP)

Args:

	ctx (context.Context): Request context
	email (string): User email
	password (string): User password

Returns:

	error: Registration error if failed

Sends OTP email for verification. User must verify OTP before account is active.
*/
func (s *AuthService) Register(ctx context.Context, email, password string) error {
	if err := utils.ValidateEmail(email); err != nil {
		return err
	}
	if err := utils.ValidatePassword(password); err != nil {
		return err
	}

	existingUser, err := s.userRepo.FindByEmail(email)
	if err != nil && err != repository.ErrUserNotFound {
		return fmt.Errorf("failed to check existing user: %w", err)
	}
	if existingUser != nil {
		return fmt.Errorf("email already registered")
	}

	passwordHash, err := utils.HashPassword(password)
	if err != nil {
		return fmt.Errorf("failed to hash password: %w", err)
	}

	user := &models.User{
		ID:            uuid.New(),
		Email:         email,
		PasswordHash:  &passwordHash,
		EmailVerified: false,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}

	if err := s.userRepo.Create(user); err != nil {
		return fmt.Errorf("failed to create user: %w", err)
	}

	otp, err := utils.GenerateOTP()
	if err != nil {
		return fmt.Errorf("failed to generate OTP: %w", err)
	}

	otpKey := otpPrefix + email
	if err := s.redisClient.Set(ctx, otpKey, otp, otpExpiry).Err(); err != nil {
		return fmt.Errorf("failed to store OTP: %w", err)
	}

	if err := s.emailService.SendOTPEmail(email, otp); err != nil {
		return fmt.Errorf("failed to send OTP email: %w", err)
	}

	return nil
}

/*
Verify OTP and activate user account

Args:

	ctx (context.Context): Request context
	email (string): User email
	otp (string): 6-digit OTP code

Returns:

	*models.AuthResponse: JWT tokens and user info
	error: Verification error if OTP is invalid

After successful verification, issues JWT tokens
*/
func (s *AuthService) VerifyOTP(ctx context.Context, email, otp string) (*models.AuthResponse, error) {
	if err := utils.ValidateEmail(email); err != nil {
		return nil, err
	}
	if err := utils.ValidateOTP(otp); err != nil {
		return nil, err
	}

	attemptKey := otpAttemptPrefix + email
	attempts, err := s.redisClient.Incr(ctx, attemptKey).Result()
	if err != nil {
		return nil, fmt.Errorf("failed to track OTP attempts: %w", err)
	}

	if attempts == 1 {
		s.redisClient.Expire(ctx, attemptKey, otpAttemptWindow)
	}

	if attempts > maxOTPAttempts {
		return nil, fmt.Errorf("too many failed attempts, please request a new OTP")
	}

	otpKey := otpPrefix + email
	storedOTP, err := s.redisClient.Get(ctx, otpKey).Result()
	if err == redis.Nil {
		return nil, fmt.Errorf("OTP expired or not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to retrieve OTP: %w", err)
	}

	if storedOTP != otp {
		return nil, fmt.Errorf("invalid OTP")
	}

	s.redisClient.Del(ctx, otpKey)
	s.redisClient.Del(ctx, attemptKey)

	if err := s.userRepo.UpdateEmailVerified(email, true); err != nil {
		return nil, fmt.Errorf("failed to verify email: %w", err)
	}

	user, err := s.userRepo.FindByEmail(email)
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	return s.generateTokens(ctx, user)
}

/*
Resend OTP email

Args:

	ctx (context.Context): Request context
	email (string): User email

Returns:

	error: Resend error if failed
*/
func (s *AuthService) ResendOTP(ctx context.Context, email string) error {
	if err := utils.ValidateEmail(email); err != nil {
		return err
	}

	user, err := s.userRepo.FindByEmail(email)
	if err == repository.ErrUserNotFound {
		return fmt.Errorf("user not found")
	}
	if err != nil {
		return fmt.Errorf("failed to find user: %w", err)
	}

	if user.EmailVerified {
		return fmt.Errorf("email already verified")
	}

	otp, err := utils.GenerateOTP()
	if err != nil {
		return fmt.Errorf("failed to generate OTP: %w", err)
	}

	otpKey := otpPrefix + email
	if err := s.redisClient.Set(ctx, otpKey, otp, otpExpiry).Err(); err != nil {
		return fmt.Errorf("failed to store OTP: %w", err)
	}

	attemptKey := otpAttemptPrefix + email
	s.redisClient.Del(ctx, attemptKey)

	if err := s.emailService.SendOTPEmail(email, otp); err != nil {
		return fmt.Errorf("failed to send OTP email: %w", err)
	}

	return nil
}

/*
Login user with email/password (NO OTP required)

Args:

	ctx (context.Context): Request context
	email (string): User email
	password (string): User password

Returns:

	*models.AuthResponse: JWT tokens and user info
	error: Login error if credentials invalid

Direct login without OTP verification
*/
func (s *AuthService) Login(ctx context.Context, email, password string) (*models.AuthResponse, error) {
	if err := utils.ValidateEmail(email); err != nil {
		return nil, err
	}
	if err := utils.ValidatePassword(password); err != nil {
		return nil, err
	}

	user, err := s.userRepo.FindByEmail(email)
	if err == repository.ErrUserNotFound {
		return nil, fmt.Errorf("invalid email or password")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	if user.PasswordHash == nil {
		return nil, fmt.Errorf("invalid email or password")
	}

	if !utils.CheckPasswordHash(password, *user.PasswordHash) {
		return nil, fmt.Errorf("invalid email or password")
	}

	if !user.EmailVerified {
		return nil, fmt.Errorf("email not verified, please verify your email first")
	}

	return s.generateTokens(ctx, user)
}

/*
Login or register user via Google OAuth

Args:

	ctx (context.Context): Request context
	code (string): OAuth authorization code

Returns:

	*models.AuthResponse: JWT tokens and user info
	error: OAuth error if failed
*/
func (s *AuthService) GoogleOAuthLogin(ctx context.Context, code string) (*models.AuthResponse, error) {
	userInfo, err := s.oauthService.ExchangeGoogleCode(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange Google code: %w", err)
	}

	user, err := s.userRepo.FindByOAuth("google", userInfo.ID)
	if err != nil && err != repository.ErrUserNotFound {
		return nil, fmt.Errorf("failed to find user by OAuth: %w", err)
	}

	if user == nil {
		existingUser, err := s.userRepo.FindByEmail(userInfo.Email)
		if err != nil && err != repository.ErrUserNotFound {
			return nil, fmt.Errorf("failed to check existing email: %w", err)
		}

		if existingUser != nil {
			return nil, fmt.Errorf("email already registered with password login")
		}

		provider := "google"
		user = &models.User{
			ID:            uuid.New(),
			Email:         userInfo.Email,
			EmailVerified: userInfo.VerifiedEmail,
			OAuthProvider: &provider,
			OAuthID:       &userInfo.ID,
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		}

		if err := s.userRepo.Create(user); err != nil {
			return nil, fmt.Errorf("failed to create OAuth user: %w", err)
		}
	}

	return s.generateTokens(ctx, user)
}

/*
CreateOAuthExchangeCode mints a single-use code standing in for an OAuth token
pair, so the callback redirect can carry the code instead of the tokens.

The code travels in a URL and is therefore not by itself a credential. It is
bound to binding, a secret the caller delivers out of band (in an HttpOnly
cookie); only its hash is stored, and ExchangeOAuthCode will not release the
tokens without it.

Args:

	ctx (context.Context): Request context
	resp (*models.AuthResponse): Tokens to hold server-side
	binding (string): Per-flow secret, delivered to the browser out of band

Returns:

	string: Single-use code to place in the redirect URL
	error: Serialisation or storage error if failed
*/
func (s *AuthService) CreateOAuthExchangeCode(ctx context.Context, resp *models.AuthResponse, binding string) (string, error) {
	code, err := utils.GenerateSecureToken()
	if err != nil {
		return "", err
	}

	payload, err := json.Marshal(oauthExchangePayload{
		BindingHash: utils.HashToken(binding),
		Tokens:      resp,
	})
	if err != nil {
		return "", fmt.Errorf("failed to encode oauth exchange payload: %w", err)
	}

	if err := s.redisClient.Set(ctx, oauthExchangeCodePrefix+code, payload, oauthExchangeCodeExpiry).Err(); err != nil {
		return "", fmt.Errorf("failed to store oauth exchange code: %w", err)
	}

	return code, nil
}

/*
ExchangeOAuthCode trades a single-use code for the tokens it stood for.

The read deletes the key in the same round trip (Redis GETDEL), so a replayed
code finds nothing regardless of how many requests race it. Consumption happens
before the binding check on purpose: a caller who presents the wrong binding
must not leave the code redeemable for someone who has it.

Args:

	ctx (context.Context): Request context
	code (string): Single-use code from the callback redirect
	binding (string): Per-flow secret presented by the browser

Returns:

	*models.AuthResponse: Tokens issued during the OAuth login
	error: Error if the code is missing, unknown, expired, already used, corrupt,
	       or not bound to the presented binding
*/
func (s *AuthService) ExchangeOAuthCode(ctx context.Context, code, binding string) (*models.AuthResponse, error) {
	if code == "" {
		return nil, fmt.Errorf("missing oauth exchange code")
	}

	raw, err := s.redisClient.GetDel(ctx, oauthExchangeCodePrefix+code).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, fmt.Errorf("invalid or expired oauth exchange code")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read oauth exchange code: %w", err)
	}

	var payload oauthExchangePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("failed to decode oauth exchange payload: %w", err)
	}

	presentedHash := utils.HashToken(binding)
	if subtle.ConstantTimeCompare([]byte(presentedHash), []byte(payload.BindingHash)) != 1 {
		return nil, fmt.Errorf("oauth exchange code was not issued to this browser")
	}

	return payload.Tokens, nil
}

/*
Refresh access token using refresh token

Args:

	ctx (context.Context): Request context
	refreshTokenString (string): Refresh token

Returns:

	*models.AuthResponse: New JWT tokens and user info
	error: Refresh error if token invalid
*/
func (s *AuthService) RefreshToken(ctx context.Context, refreshTokenString string) (*models.AuthResponse, error) {
	claims, err := s.jwtService.ValidateToken(refreshTokenString)
	if err != nil {
		return nil, fmt.Errorf("invalid refresh token")
	}

	if claims.TokenType != "refresh" {
		return nil, fmt.Errorf("invalid token type")
	}

	tokenHash := utils.HashToken(refreshTokenString)
	storedToken, err := s.tokenRepo.FindByTokenHash(tokenHash)
	if err == repository.ErrTokenNotFound {
		return nil, fmt.Errorf("refresh token not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find refresh token: %w", err)
	}

	if storedToken.ExpiresAt.Before(time.Now()) {
		return nil, fmt.Errorf("refresh token expired")
	}

	userID, err := uuid.Parse(claims.UserID)
	if err != nil {
		return nil, fmt.Errorf("invalid user ID in token")
	}

	user, err := s.userRepo.FindByID(userID)
	if err == repository.ErrUserNotFound {
		return nil, fmt.Errorf("user not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find user: %w", err)
	}

	// The token being rotated is revoked by hash. Its owner is not needed here —
	// the caller is being handed a fresh pair — and the error stays ignored, as
	// it was before Revoke reported an owner: the token being replaced is
	// bounded by its own expiry either way.
	_, _ = s.tokenRepo.Revoke(tokenHash)

	return s.generateTokens(ctx, user)
}

// ErrRefreshTokenAlreadyRevoked is returned by Logout when the supplied refresh
// token exists but has already been revoked. Handlers map it to 401 so a
// repeated logout is reported as an auth failure rather than a server fault.
var ErrRefreshTokenAlreadyRevoked = errors.New("refresh token already revoked")

/*
Logout user by revoking refresh token

Returns the id of the user the token belonged to, so the caller can drop that
user's cached profile. /logout is not behind RequireAuth (a client whose access
token has expired must still be able to log out), so the refresh token on the
request is the only identity there is — and the id is taken from the row the
revoke just updated rather than from the token.

That is the whole point: recovering the id by validating the token would name no
user for every token this service refuses — an older format, an expired one, a
token minted before an issuer or audience change — and those are exactly the
sessions a validator change produces. Their profiles would stay in the cache
until the TTL ran out, which is the stale-profile bug this eviction exists to
close. A row that had something to revoke always names its owner.

Args:

	ctx (context.Context): Request context
	refreshTokenString (string): Refresh token to revoke

Returns:

	uuid.UUID: Owner of the revoked token.
	error: ErrRefreshTokenAlreadyRevoked when the token was already revoked or
	       was never issued, wrapped db error otherwise.
*/
func (s *AuthService) Logout(ctx context.Context, refreshTokenString string) (uuid.UUID, error) {
	tokenHash := utils.HashToken(refreshTokenString)

	userID, err := s.tokenRepo.Revoke(tokenHash)
	if err != nil {
		if errors.Is(err, repository.ErrTokenNotFound) {
			return uuid.Nil, ErrRefreshTokenAlreadyRevoked
		}
		return uuid.Nil, fmt.Errorf("failed to revoke token: %w", err)
	}

	return userID, nil
}

func (s *AuthService) generateTokens(ctx context.Context, user *models.User) (*models.AuthResponse, error) {
	accessToken, err := s.jwtService.GenerateAccessToken(user)
	if err != nil {
		return nil, fmt.Errorf("failed to generate access token: %w", err)
	}

	refreshToken, err := s.jwtService.GenerateRefreshToken(user)
	if err != nil {
		return nil, fmt.Errorf("failed to generate refresh token: %w", err)
	}

	refreshTokenHash := utils.HashToken(refreshToken)
	tokenRecord := &models.RefreshToken{
		ID:        uuid.New(),
		UserID:    user.ID,
		TokenHash: refreshTokenHash,
		ExpiresAt: time.Now().Add(s.jwtService.refreshTokenExpiry),
		CreatedAt: time.Now(),
		Revoked:   false,
	}

	if err := s.tokenRepo.Create(tokenRecord); err != nil {
		return nil, fmt.Errorf("failed to store refresh token: %w", err)
	}

	return &models.AuthResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresIn:    int64(s.jwtService.GetAccessTokenExpiry().Seconds()),
		User:         user,
	}, nil
}

// compile-time interface satisfaction check
// (imported in service package to avoid circular dep — checked via build)
