package middleware

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
)

// Claims is the payload auth-service signs, field for field.
//
// Read UserID rather than the embedded RegisteredClaims.Subject: both map to
// the "sub" claim, and encoding/json keeps only the shallower field for a
// duplicated name, so Subject is empty after every parse. A handler wired to
// Subject would compile and silently see no user.
type Claims struct {
	UserID        string `json:"sub"`
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	TokenType     string `json:"type,omitempty"`
	jwt.RegisteredClaims
}

const (
	// clockLeeway tolerates a small clock difference between this service and
	// the one that minted the token.
	clockLeeway = 30 * time.Second

	// keyLookupTimeout bounds the key read and any refresh it triggers, so a
	// slow key store cannot pin a request goroutine.
	keyLookupTimeout = 5 * time.Second
)

// JWT verifies a bearer token against auth-service's published keys and records
// the subject, so handlers can attribute an action to a user.
//
// There is no bypass: every route behind this middleware needs a token auth-service
// actually signed. A development shortcut that accepted a fixed bearer value was
// removed deliberately — local development mints a real token instead, which
// exercises this verifier rather than skipping it.
func JWT(keys interfaces.KeyStore) fiber.Handler {
	return func(c fiber.Ctx) error {
		authorization := c.Get(fiber.HeaderAuthorization)
		if !strings.HasPrefix(authorization, "Bearer ") {
			log.Printf("jwt: missing bearer token")
			return utils.UnauthorizedError(c, "missing bearer token")
		}

		rawToken := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))

		claims := &Claims{}
		// keyErr carries the key store's own failure out of the keyfunc. jwt v5
		// wraps a keyfunc error in ErrTokenUnverifiable, which also covers
		// malformed-key cases, so this is what keeps "no such key" (401) apart
		// from "the store is down" (503).
		var keyErr error

		token, err := jwt.ParseWithClaims(rawToken, claims, func(token *jwt.Token) (any, error) {
			ctx, cancel := context.WithTimeout(c.Context(), keyLookupTimeout)
			defer cancel()

			kid, _ := token.Header["kid"].(string)
			key, lookupErr := keys.PublicKey(ctx, kid)
			if lookupErr != nil {
				keyErr = lookupErr
				return nil, lookupErr
			}
			return key, nil
		},
			jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
			jwt.WithExpirationRequired(),
			jwt.WithLeeway(clockLeeway),
		)

		switch {
		case keyErr != nil && errors.Is(keyErr, interfaces.ErrKeyNotFound):
			log.Printf("jwt: no cached key for token: %v", keyErr)
			return utils.UnauthorizedError(c, "invalid token")
		case keyErr != nil:
			// No key was ever tried, so nothing is known about the token. A
			// client answering 401 here would go and re-authenticate against a
			// dependency that is already broken.
			log.Printf("jwt: key lookup failed: %v", keyErr)
			return utils.ServiceUnavailableError(c, "authentication is unavailable")
		case err != nil || !token.Valid:
			log.Printf("jwt: rejected token: %v", err)
			return utils.UnauthorizedError(c, "invalid token")
		}

		// An access token and a refresh token are signed with the same key, so
		// only this claim tells them apart. auth-service's own middleware
		// applies the same rule; without it a refresh token is a long-lived
		// credential for every route here.
		if claims.TokenType == "refresh" {
			return utils.UnauthorizedError(c, "refresh token cannot be used for authentication")
		}
		if claims.UserID == "" {
			return utils.UnauthorizedError(c, "token has no subject")
		}

		c.Locals("user_id", claims.UserID)
		c.Locals("claims", claims)
		return c.Next()
	}
}
