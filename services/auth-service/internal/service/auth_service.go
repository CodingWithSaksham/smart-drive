package service

import (
	"context"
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
)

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

	s.tokenRepo.Revoke(tokenHash)

	return s.generateTokens(ctx, user)
}

// ErrRefreshTokenAlreadyRevoked is returned by Logout when the supplied refresh
// token exists but has already been revoked. Handlers map it to 401 so a
// repeated logout is reported as an auth failure rather than a server fault.
var ErrRefreshTokenAlreadyRevoked = errors.New("refresh token already revoked")

/*
Logout user by revoking refresh token

Args:

	ctx (context.Context): Request context
	refreshTokenString (string): Refresh token to revoke

Returns:

	error: Logout error if failed
*/
func (s *AuthService) Logout(ctx context.Context, refreshTokenString string) error {
	tokenHash := utils.HashToken(refreshTokenString)
	if err := s.tokenRepo.Revoke(tokenHash); err != nil {
		if errors.Is(err, repository.ErrTokenNotFound) {
			return ErrRefreshTokenAlreadyRevoked
		}
		return fmt.Errorf("failed to revoke token: %w", err)
	}
	return nil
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
