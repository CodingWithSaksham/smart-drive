package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/recover"
)

func main() {
	cfg := config.Load()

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

	app := fiber.New(fiber.Config{AppName: "Event Microservice"})
	app.Use(recover.New())
	app.Use(logger.New())

	healthHandler := handlers.NewHealthHandler()
	app.Get("/health", healthHandler.Check)

	api := app.Group("/api/v1/events")
	api.Use(middleware.JWT(jwksStore))
	api.Get("/", handlers.List)
	api.Post("/", handlers.Create)
	api.Get("/:eventID", handlers.Get)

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
