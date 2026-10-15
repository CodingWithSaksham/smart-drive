// Package app assembles the auth service: the Fiber app, its middleware chain
// and every route it serves.
//
// The assembly used to sit inline in cmd/api/main.go, in package main, where no
// test could reach it. That is why the integration suite built an app of its own
// and reimplemented RequireAuth beside it, and why an edit to the route table
// could leave every group green while the edge proxied nothing. The wiring lives
// here so the suites run the thing a deployment serves.
package app

import (
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// Deps are the collaborators the service is assembled from: the two stores the
// process has already opened, and the mail sender — the one dependency a test
// has to substitute, because register sends its OTP through it and the suites
// capture the code instead of delivering it.
type Deps struct {
	DB      *gorm.DB
	Redis   *redis.Client
	Emailer service.EmailSender
	// Limit is the limiter both /v1 groups run. Nil means the production one,
	// ten requests a minute per client address, which is what a deployment
	// gets. A test replaces it — keeping the same middleware, at a ceiling its
	// own request volume fits under — because app.Test presents every request
	// from the same placeholder address, so a suite would otherwise be
	// answering to the limiter rather than to the handler it came to exercise.
	Limit fiber.Handler
}

// New builds the app the process serves: the middleware chain, the probes, the
// JWKS document, and the two route groups with their prefixes.
//
// It is the whole of what cmd/api used to do between connecting to its stores
// and listening on a port, and it is deliberately the only copy: a route, a
// prefix or a middleware order that changes here changes what every test in
// this repository drives.
func New(cfg *config.Config, deps Deps) (*fiber.App, error) {
	userRepo := repository.NewUserRepository(deps.DB)
	tokenRepo := repository.NewTokenRepository(deps.DB)

	jwtService, err := service.NewJWTService(cfg)
	if err != nil {
		return nil, fmt.Errorf("init JWT service: %w", err)
	}

	oauthService := service.NewOAuthService(cfg)
	authService := service.NewAuthService(userRepo, tokenRepo, jwtService, deps.Emailer, oauthService, deps.Redis)

	authHandler := handlers.NewAuthHandler(authService, handlers.NewRedisUserCache(deps.Redis), cfg.JWT.AccessTokenExpiry)
	oauthHandler := handlers.NewOAuthHandler(authService, oauthService, cfg)
	jwksHandler := handlers.NewJWKSHandler(jwtService)
	healthHandler := handlers.NewHealthHandler("auth-service", handlers.HealthProbes{
		Database: handlers.PostgresProbe(deps.DB),
		Redis:    handlers.RedisProbe(deps.Redis),
	})

	authMiddleware := middleware.NewAuthMiddleware(jwtService, userRepo)

	limit := deps.Limit
	if limit == nil {
		limit = middleware.NewRateLimiter(deps.Redis).AuthLimit()
	}

	app := fiber.New(fiber.Config{
		AppName:      "Auth Microservice",
		ErrorHandler: errorHandler,
	})

	app.Use(recover.New())
	app.Use(logger.New(logger.Config{
		Format: "[${time}] ${status} - ${method} ${path} (${latency})\n",
	}))
	app.Use(middleware.ConfigureCORS(cfg))

	// The probes sit at the service root, unauthenticated, and the edge's
	// /api/auth/* route reaches them (/api/auth/healthz). /health is the alias
	// existing clients poll: same handler, same verdict.
	app.Get("/healthz", healthHandler.Live)
	app.Get("/ready", healthHandler.Check)
	app.Get("/health", healthHandler.Check)
	app.Get("/.well-known/jwks.json", jwksHandler.GetJWKS)
	app.Get("/jwks", jwksHandler.GetJWKS)

	// The edge's /api/auth/* route strips /api/auth before the request reaches
	// the service, so the service serves what remains: /v1/*, published as
	// /api/auth/v1/*. event-service follows the same invariant.
	auth := app.Group("/v1")
	auth.Use(limit)

	auth.Post("/register", authHandler.Register)
	auth.Post("/verify-otp", authHandler.VerifyOTP)
	auth.Post("/resend-otp", authHandler.ResendOTP)
	auth.Post("/login", authHandler.Login)
	auth.Post("/refresh", authHandler.RefreshToken)
	auth.Post("/logout", authHandler.Logout)

	auth.Get("/me", authMiddleware.RequireAuth(), authHandler.GetMe)

	oauth := app.Group("/v1/oauth")
	oauth.Use(limit)

	oauth.Get("/google", oauthHandler.GoogleAuth)
	oauth.Get("/google/callback", oauthHandler.GoogleCallback)
	oauth.Post("/exchange", oauthHandler.GoogleExchange)

	return app, nil
}

// errorHandler renders every error no handler dealt with itself.
func errorHandler(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	message := "Internal Server Error"

	if e, ok := err.(*fiber.Error); ok {
		code = e.Code
		message = e.Message
	}

	return c.Status(code).JSON(fiber.Map{
		"error":   fmt.Sprintf("%d", code),
		"message": message,
	})
}
