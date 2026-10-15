package main

import (
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/recover"
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	db, err := database.NewPostgresDB(cfg.Database.URL)
	if err != nil {
		log.Fatalf("Failed to connect to database: %v", err)
	}
	// Retrieve the underlying *sql.DB for cleanup on shutdown.
	sqlDB, err := db.DB()
	if err != nil {
		log.Fatalf("Failed to get sql.DB: %v", err)
	}
	defer sqlDB.Close()
	log.Println("Connected to PostgreSQL")

	redisClient, err := database.NewRedisClient(cfg.Redis.URL)
	if err != nil {
		log.Fatalf("Failed to connect to Redis: %v", err)
	}
	defer redisClient.Close()
	log.Println("Connected to Redis")

	userRepo := repository.NewUserRepository(db)
	tokenRepo := repository.NewTokenRepository(db)

	jwtService, err := service.NewJWTService(cfg)
	if err != nil {
		log.Fatalf("Failed to initialize JWT service: %v", err)
	}
	log.Println("JWT service initialized")

	emailService := service.NewEmailService(cfg)
	oauthService := service.NewOAuthService(cfg)
	authService := service.NewAuthService(userRepo, tokenRepo, jwtService, emailService, oauthService, redisClient)

	authHandler := handlers.NewAuthHandler(authService, handlers.NewRedisUserCache(redisClient), cfg.JWT.AccessTokenExpiry)
	oauthHandler := handlers.NewOAuthHandler(authService, oauthService, cfg)
	jwksHandler := handlers.NewJWKSHandler(jwtService)
	healthHandler := handlers.NewHealthHandler("auth-service", handlers.HealthProbes{
		Database: handlers.PostgresProbe(db),
		Redis:    handlers.RedisProbe(redisClient),
	})

	authMiddleware := middleware.NewAuthMiddleware(jwtService, userRepo)
	rateLimiter := middleware.NewRateLimiter(redisClient)

	app := fiber.New(fiber.Config{
		AppName:      "Auth Microservice",
		ErrorHandler: customErrorHandler,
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
	auth.Use(rateLimiter.AuthLimit())

	auth.Post("/register", authHandler.Register)
	auth.Post("/verify-otp", authHandler.VerifyOTP)
	auth.Post("/resend-otp", authHandler.ResendOTP)
	auth.Post("/login", authHandler.Login)
	auth.Post("/refresh", authHandler.RefreshToken)
	auth.Post("/logout", authHandler.Logout)

	auth.Get("/me", authMiddleware.RequireAuth(), authHandler.GetMe)

	oauth := app.Group("/v1/oauth")
	oauth.Use(rateLimiter.AuthLimit())

	oauth.Get("/google", oauthHandler.GoogleAuth)
	oauth.Get("/google/callback", oauthHandler.GoogleCallback)
	oauth.Post("/exchange", oauthHandler.GoogleExchange)

	port := cfg.Server.Port
	log.Printf("Server starting on port %s", port)
	log.Printf("Environment: %s", cfg.Server.Env)

	go func() {
		if err := app.Listen(":" + port); err != nil {
			log.Fatalf("Server failed to start: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")
	if err := app.Shutdown(); err != nil {
		log.Fatalf("Server shutdown failed: %v", err)
	}

	log.Println("Server stopped gracefully")
}

func customErrorHandler(c fiber.Ctx, err error) error {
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
