package middleware

import (
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
)

/*
ConfigureCORS allows the frontend origin to call this service from a browser.

It takes the origin rather than the whole configuration so this package does not
depend on how configuration is loaded — the only thing it needs from a deployment
is the one string.

The middleware must be registered before the routes that require a token: a
preflight carries no Authorization header, so Fiber's CORS handler answers it
itself (204) and stops the chain. Registered after the JWT middleware, every
preflight would be refused as an unauthenticated request and the browser would
report a CORS failure that says nothing about the cause.

Args:

	frontendURL (string): The single origin allowed to call this service

Returns:

	fiber.Handler: Configured CORS middleware
*/
func ConfigureCORS(frontendURL string) fiber.Handler {
	return cors.New(cors.Config{
		AllowOrigins: []string{frontendURL},
		AllowMethods: []string{
			fiber.MethodGet,
			fiber.MethodPost,
			fiber.MethodPut,
			fiber.MethodDelete,
			fiber.MethodOptions,
		},
		AllowHeaders: []string{
			"Origin",
			"Content-Type",
			"Accept",
			"Authorization",
		},
		// X-Request-Id and nothing else. There is no rate limiter here, so no
		// X-RateLimit-* or Retry-After to expose: advertising headers that never
		// appear is a promise the service cannot keep, and a client that reads
		// them would be reading nulls.
		//
		// The request id is the exception because the service does send it on
		// every response — requestid.New() is registered in app.go, and without
		// this line a browser cannot read it. The id is the only handle a user
		// has to quote for a failure an operator would otherwise have to find by
		// timestamp.
		ExposeHeaders:    []string{fiber.HeaderXRequestID},
		AllowCredentials: true,
		MaxAge:           3600,
	})
}
