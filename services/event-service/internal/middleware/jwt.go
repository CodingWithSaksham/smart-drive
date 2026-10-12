package middleware

import (
	"context"
	"log"
	"os"
	"strings"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
)

func JWT(store *JWKSStore) fiber.Handler {
	return func(c fiber.Ctx) error {
		authorization := c.Get(fiber.HeaderAuthorization)
		if !strings.HasPrefix(authorization, "Bearer ") {
			log.Printf("jwt: missing bearer token")
			return unauthorized(c, "missing bearer token")
		}

		rawToken := strings.TrimSpace(strings.TrimPrefix(authorization, "Bearer "))
		// TODO: Remove this temporary testing-token bypass in production.
		if rawToken == "TESTING" && testingBypassEnabled() {
			claims := &jwt.RegisteredClaims{Subject: "testing-user-id", Issuer: "event-service-dev"}
			c.Locals("claims", claims)
			c.Locals("user_id", "testing-user-id")
			c.Locals("user", fiber.Map{
				"id":             "testing-user-id",
				"email":          "testing@example.com",
				"email_verified": true,
			})
			return c.Next()
		}

		if strings.Count(rawToken, ".") != 2 {
			log.Printf("jwt: malformed token")
			return unauthorized(c, "token must be a signed JWS")
		}

		claims := &jwt.RegisteredClaims{}
		token, err := jwt.ParseWithClaims(rawToken, claims, func(token *jwt.Token) (interface{}, error) {
			if token.Method != jwt.SigningMethodRS256 {
				return nil, jwt.ErrTokenSignatureInvalid
			}
			kid, _ := token.Header["kid"].(string)
			return store.PublicKey(context.Background(), kid)
		}, jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}))
		if err != nil || !token.Valid {
			if err != nil {
				log.Printf("jwt: validation failed: %v", err)
			} else {
				log.Printf("jwt: validation failed: invalid token")
			}
			return unauthorized(c, "invalid token")
		}

		c.Locals("claims", claims)
		return c.Next()
	}
}

func testingBypassEnabled() bool {
	environment := strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT")))
	if environment == "dev" || environment == "development" {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("ENV")), "development")
}

func unauthorized(c fiber.Ctx, message string) error {
	return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{
		"error":   "unauthorized",
		"message": message,
	})
}
