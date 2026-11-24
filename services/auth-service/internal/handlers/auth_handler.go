package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

const userCachePrefix = "user_profile:"

// AuthHandler handles HTTP requests for authentication endpoints.
// It owns the response-level cache for user profiles — keeping
// caching out of the service layer where it would mix business logic
// with infrastructure concerns.
type AuthHandler struct {
	authService  interfaces.AuthServiceInterface
	cache        interfaces.UserCache
	userCacheTTL time.Duration
}

// NewAuthHandler wires the handler to its dependencies.
// Pass nil for cache to disable user-profile caching entirely.
func NewAuthHandler(authService interfaces.AuthServiceInterface, cache interfaces.UserCache, userCacheTTL time.Duration) *AuthHandler {
	return &AuthHandler{
		authService:  authService,
		cache:        cache,
		userCacheTTL: userCacheTTL,
	}
}

// cacheUser serialises user to JSON and stores it under user_profile:<id>.
// Failures are silently swallowed, a cache miss is never fatal.
func (h *AuthHandler) cacheUser(ctx context.Context, user *models.User) {
	if h.cache == nil {
		return
	}
	b, err := json.Marshal(user)
	if err != nil {
		return
	}
	h.cache.Set(ctx, userCachePrefix+user.ID.String(), b, h.userCacheTTL)
}

// getCachedUser fetches a user from cache. Returns nil on miss or any error.
func (h *AuthHandler) getCachedUser(ctx context.Context, userID string) *models.User {
	if h.cache == nil {
		return nil
	}
	raw, err := h.cache.Get(ctx, userCachePrefix+userID)
	if err != nil {
		return nil
	}
	var user models.User
	if err := json.Unmarshal(raw, &user); err != nil {
		return nil
	}
	return &user
}

// evictUser removes the cached profile for userID. Silently ignores errors.
func (h *AuthHandler) evictUser(ctx context.Context, userID string) {
	if h.cache == nil {
		return
	}
	_ = h.cache.Del(ctx, userCachePrefix+userID)
}

// internalError answers an error this service cannot put at the caller's door:
// a store that did not answer, a token that could not be minted, a hash that
// could not be computed.
//
// The body carries a constant and never the error's own text. A service error
// wraps whatever failed underneath it, and what fails underneath is a driver —
// whose message is built from the connection config and names the host, the
// port, and sometimes the user and the password. Every route here answers an
// unauthenticated caller, so the text would hand a stranger the address of a
// store this service owns; the 500 is the caller's whole answer, and /ready
// renders the same failure for the operator by type and never by text.
func internalError(c fiber.Ctx) error {
	return utils.InternalError(c, "Internal Server Error")
}

/*
RefreshToken exchanges a valid refresh token for a new access + refresh token pair.
The old refresh token is revoked (token rotation).

POST /api/auth/v1/refresh
Body: {"refresh_token":"..."}

Returns:

	200: AuthResponse with fresh token pair.
	400: Malformed request body.
	401: Token invalid, expired, revoked, or wrong type.
	500: Unexpected server error.
*/
func (h *AuthHandler) RefreshToken(c fiber.Ctx) error {
	var req models.RefreshTokenRequest
	if err := c.Bind().JSON(&req); err != nil {
		return utils.ValidationError(c, "Invalid request body")
	}

	authResp, err := h.authService.RefreshToken(c.Context(), req.RefreshToken)
	if err != nil {
		// The refusals the service produces for a token it will not exchange are
		// the caller's own credential being bad, and they are named here. What
		// is left is a lookup or a store that failed underneath, and reporting
		// that as a 401 sends the client to re-authenticate against the thing
		// that is already broken — so it falls through to the internal error,
		// where an unrecognized failure lands rather than being attributed to
		// the caller by default.
		switch err.Error() {
		case "invalid refresh token", "invalid token type", "refresh token not found",
			"refresh token expired", "invalid user ID in token", "user not found":
			return utils.UnauthorizedError(c, err.Error())
		}
		return internalError(c)
	}

	return utils.SuccessResponse(c, fiber.StatusOK, authResp)
}

/*
Logout revokes the supplied refresh token and evicts the user's cached profile.

POST /api/auth/v1/logout
Body: {"refresh_token":"..."}

Returns:

	200: {"message":"Logged out successfully"}
	400: Malformed request body.
	401: Refresh token was not found or is already revoked.
	500: Unexpected server error.
*/
func (h *AuthHandler) Logout(c fiber.Ctx) error {
	var req models.RefreshTokenRequest
	if err := c.Bind().JSON(&req); err != nil {
		return utils.ValidationError(c, "Invalid request body")
	}

	// /logout is deliberately not behind RequireAuth — a client whose access
	// token has expired must still be able to log out and revoke its session —
	// so Locals carries no identity on this route. The refresh token the body
	// carries is the only one, and Logout reads the owner back out of it.
	userID, err := h.authService.Logout(c.Context(), req.RefreshToken)
	if err != nil {
		if errors.Is(err, service.ErrRefreshTokenAlreadyRevoked) {
			return utils.UnauthorizedError(c, "refresh token already revoked")
		}
		return internalError(c)
	}
	if userID != uuid.Nil {
		h.evictUser(c.Context(), userID.String())
	}

	return utils.SuccessResponse(c, fiber.StatusOK, fiber.Map{
		"message": "Logged out successfully",
	})
}

/*
GetMe returns the profile of the currently authenticated user.
Serves from the Redis cache when available; falls back to the value
injected by RequireAuth middleware (which itself hit Postgres).
The response is re-cached on every miss so subsequent calls are fast.

GET /api/auth/v1/me
Headers: Authorization: Bearer <access_token>

Returns:

	200: models.User.
	401: Missing or invalid token (enforced by upstream middleware).
*/
func (h *AuthHandler) GetMe(c fiber.Ctx) error {
	user := c.Locals("user").(*models.User)

	// Try cache first.
	if cached := h.getCachedUser(c.Context(), user.ID.String()); cached != nil {
		return utils.SuccessResponse(c, fiber.StatusOK, cached)
	}

	// Cache miss - persist the DB-loaded user so the next call is fast.
	h.cacheUser(c.Context(), user)

	return utils.SuccessResponse(c, fiber.StatusOK, user)
}
