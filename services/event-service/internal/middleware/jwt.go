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
	UserID string `json:"sub"`
	// Role is the account's role, copied from the row when auth-service signed
	// the token. It is present on access tokens only — a refresh token carries
	// no role at all, because a refresh token is not used for authorization and
	// a claim nobody reads is a claim that will one day be read by mistake.
	//
	// Omitempty is on the struct tag for the same reason auth-service writes it:
	// an ordinary user's token is the one that may simply not carry the claim.
	Role      string `json:"role,omitempty"`
	TokenType string `json:"type,omitempty"`
	jwt.RegisteredClaims
}

// roleAdmin is the one role value that grants administrative access.
//
// The two services that share this claim are separate Go modules with no common
// package, so the value is restated rather than imported.
//
// WHERE IT COMES FROM, because nothing in this repository writes it yet. The
// role is emitted by auth-service's RBAC work, which lives on the branch
// worktree-feat+auth-missing-features as models.RoleAdmin and is not on this
// branch or on main. Until it lands, no access token carries a role, so every
// caller reads as an ordinary user and every write route below answers 403 --
// correctly, and uselessly. This is not a bug to work around here: the two
// changes are one contract and have to ship together.
//
// Nothing in this service could have made the claim appear, and nothing here
// should be relaxed to cover for its absence. Reading a missing role as
// administrative would hand the platform's only authorization boundary to every
// signed-in account the moment the token shape changed.
//
// There is deliberately no roleUser beside it. Every question this service asks
// is "is this caller an administrator?", and the only value that answers yes is
// this one — so the ordinary-user case is the absence of a match rather than a
// second constant that a comparison could be written against backwards.
const roleAdmin = "admin"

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

		// The decision, not the claim. Every layer downstream asks whether this
		// caller is an administrator, and recording the answer here is what
		// makes that one comparison rather than one per package — a second
		// comparison somewhere else could be written backwards, or against the
		// ordinary-user string, without this one noticing.
		//
		// The comparison is the fail-closed form on purpose: a token with no
		// role, a refresh token, a role this build has never heard of, and a
		// token minted before the claim existed all land on false. Failing
		// closed costs an administrator one refusal; failing open costs the
		// platform its only authorization boundary.
		c.Locals("is_admin", claims.Role == roleAdmin)

		return c.Next()
	}
}
