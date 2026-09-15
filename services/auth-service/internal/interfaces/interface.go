package interfaces

import (
	"context"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
)

// AuthServiceInterface defines every method the handlers depend on.
// Keeping an interface here allows the handlers to be fully unit-tested
// without a real database, Redis, or SMTP server.
type AuthServiceInterface interface {
	Register(ctx context.Context, email, password string) error
	VerifyOTP(ctx context.Context, email, otp string) (*models.AuthResponse, error)
	ResendOTP(ctx context.Context, email string) error
	Login(ctx context.Context, email, password string) (*models.AuthResponse, error)
	RefreshToken(ctx context.Context, refreshToken string) (*models.AuthResponse, error)
	Logout(ctx context.Context, refreshToken string) error
	GoogleOAuthLogin(ctx context.Context, code string) (*models.AuthResponse, error)
	CreateOAuthExchangeCode(ctx context.Context, resp *models.AuthResponse, binding string) (string, error)
	ExchangeOAuthCode(ctx context.Context, code, binding string) (*models.AuthResponse, error)
}

// JWKSProvider is the minimal interface the JWKS handler depends on.
type JWKSProvider interface {
	GetJWKS() (*service.JWKS, error)
}

// UserCache is a minimal key-value store for user profile caching.
// The handler uses only Set, Get, and Del — keeping the interface
// narrow makes it trivially mockable in tests without a real Redis server.
type UserCache interface {
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	Get(ctx context.Context, key string) ([]byte, error)
	Del(ctx context.Context, key string) error
}
