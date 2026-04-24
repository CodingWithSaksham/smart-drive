package middleware

import (
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

type AuthMiddleware struct {
	jwtService *service.JWTService
	userRepo   *repository.UserRepository
}

/*
Create new auth middleware

Args:

	jwtService (*service.JWTService): JWT service
	userRepo (*repository.UserRepository): User repository

Returns:

	*AuthMiddleware: Initialized auth middleware
*/
func NewAuthMiddleware(jwtService *service.JWTService, userRepo *repository.UserRepository) *AuthMiddleware {
	return &AuthMiddleware{
		jwtService: jwtService,
		userRepo:   userRepo,
	}
}

/*
Middleware to require authentication

# Validates JWT token and loads user into context

Returns:

	401: If token is missing, invalid, or expired
	500: If user not found
*/
func (m *AuthMiddleware) RequireAuth() fiber.Handler {
	return func(c fiber.Ctx) error {
		// Extract token from Authorization header
		authHeader := c.Get("Authorization")
		if authHeader == "" {
			return utils.UnauthorizedError(c, "Missing authorization header")
		}

		// Check Bearer prefix
		parts := strings.Split(authHeader, " ")
		if len(parts) != 2 || parts[0] != "Bearer" {
			return utils.UnauthorizedError(c, "Invalid authorization header format")
		}

		tokenString := parts[1]

		// Validate token
		claims, err := m.jwtService.ValidateToken(tokenString)
		if err != nil {
			return utils.UnauthorizedError(c, "Invalid or expired token")
		}

		// Verify it's an access token (not refresh)
		if claims.TokenType == "refresh" {
			return utils.UnauthorizedError(c, "Refresh token cannot be used for authentication")
		}

		// Load user
		userID, err := uuid.Parse(claims.UserID)
		if err != nil {
			return utils.UnauthorizedError(c, "Invalid user ID in token")
		}

		user, err := m.userRepo.FindByID(userID)
		if err != nil {
			return utils.UnauthorizedError(c, "User not found")
		}

		// Store user in context
		c.Locals("user", user)
		c.Locals("user_id", user.ID)

		return c.Next()
	}
}

/*
Optional auth middleware

Loads user if valid token present, but doesn't require it
*/
func (m *AuthMiddleware) OptionalAuth() fiber.Handler {
	return func(c fiber.Ctx) error {
		authHeader := c.Get("Authorization")
		if authHeader == "" {
			return c.Next()
		}

		parts := strings.Split(authHeader, " ")
		if len(parts) != 2 || parts[0] != "Bearer" {
			return c.Next()
		}

		tokenString := parts[1]
		claims, err := m.jwtService.ValidateToken(tokenString)
		if err != nil {
			return c.Next()
		}

		if claims.TokenType == "refresh" {
			return c.Next()
		}

		userID, err := uuid.Parse(claims.UserID)
		if err != nil {
			return c.Next()
		}

		user, err := m.userRepo.FindByID(userID)
		if err != nil {
			return c.Next()
		}

		c.Locals("user", user)
		c.Locals("user_id", user.ID)

		return c.Next()
	}
}
