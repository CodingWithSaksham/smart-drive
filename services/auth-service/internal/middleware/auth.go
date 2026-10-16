package middleware

import (
	"errors"
	"strings"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

type AuthMiddleware struct {
	jwtService *service.JWTService
	userRepo   interfaces.UserLookup
}

/*
Create new auth middleware

Args:

	jwtService (*service.JWTService): JWT service
	userRepo (interfaces.UserLookup): User lookup, usually *repository.UserRepository

Returns:

	*AuthMiddleware: Initialized auth middleware
*/
func NewAuthMiddleware(jwtService *service.JWTService, userRepo interfaces.UserLookup) *AuthMiddleware {
	return &AuthMiddleware{
		jwtService: jwtService,
		userRepo:   userRepo,
	}
}

/*
Middleware to require authentication

# Validates JWT token and loads user into context

Returns:

	401: If token is missing, invalid, or expired, or the account it names is gone
	503: If the user lookup itself failed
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
			// The store reports absence with its own sentinel and everything
			// else as a wrapped failure, and the two are not the same answer. A
			// caller told 401 for a lookup that never ran throws away a refresh
			// token that is still good and goes to re-authenticate against a
			// dependency that is already broken — so an unusable lookup is a
			// 503, and the client's move is to retry, not to log in again.
			// event-service's middleware draws the same line for its own key
			// store.
			if !errors.Is(err, repository.ErrUserNotFound) {
				return utils.ErrorResponse(c, fiber.StatusServiceUnavailable,
					"service_unavailable", "authentication is unavailable")
			}
			return utils.UnauthorizedError(c, "User not found")
		}

		// Store user in context
		c.Locals("user", user)
		c.Locals("user_id", user.ID)

		return c.Next()
	}
}
