package middleware

import (
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/cors"
)

/*
Configure CORS middleware

Args:

	cfg (*config.Config): Application configuration

Returns:

	fiber.Handler: Configured CORS middleware
*/
func ConfigureCORS(cfg *config.Config) fiber.Handler {
	return cors.New(cors.Config{
		AllowOrigins: []string{cfg.App.FrontendURL},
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
		AllowCredentials: true,
		ExposeHeaders: []string{
			"X-RateLimit-Limit",
			"X-RateLimit-Remaining",
			"Retry-After",
		},
		MaxAge: 3600,
	})
}
