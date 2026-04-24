package interfaces

import (
	"context"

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
}

// JWKSProvider is the minimal interface the JWKS handler depends on.
type JWKSProvider interface {
	GetJWKS() (*service.JWKS, error)
}
