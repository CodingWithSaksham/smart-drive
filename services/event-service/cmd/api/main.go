package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/repository"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/recover"
)

func main() {
	cfg := config.Load()

	db, err := database.NewPostgresDB(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("failed to initialize database: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		log.Fatalf("failed to get database connection: %v", err)
	}
	defer sqlDB.Close()

	redisClient, err := database.NewRedisClient(cfg.RedisURL)
	if err != nil {
		log.Fatalf("failed to initialize Redis: %v", err)
	}
	defer redisClient.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	jwksStore, err := middleware.NewJWKSStore(cfg.RedisURL, cfg.RedisKey)
	if err != nil {
		log.Fatalf("failed to initialize JWKS store: %v", err)
	}
	defer jwksStore.Close()
	if err := jwksStore.Sync(ctx, cfg.JWKSURL); err != nil {
		log.Fatalf("failed to load JWKS: %v", err)
	}

	eventHandler := handlers.NewEventHandler(repository.NewEventRepository(db))

	app := fiber.New(fiber.Config{AppName: "Event Microservice"})
	app.Use(recover.New())
	app.Use(logger.New())

	healthHandler := handlers.NewHealthHandler(db, redisClient)
	app.Get("/health", healthHandler.Check)

	api := app.Group("/api/v1/events")
	api.Use(middleware.JWT(jwksStore))
	api.Get("/", eventHandler.List)
	api.Post("/", eventHandler.Create)
	api.Get("/upload_link", eventHandler.UploadLinks)
	// Keep static routes before the dynamic event-name route so Fiber does not
	// interpret "upload_link" as an event name.
	api.Get("/:eventName", eventHandler.Get)

	go func() {
		if err := app.Listen(":" + cfg.Port); err != nil {
			log.Fatalf("event service failed to start: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	if err := app.Shutdown(); err != nil {
		log.Fatalf("event service shutdown failed: %v", err)
	}
}
