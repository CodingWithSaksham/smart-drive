package main

import (
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
)

// main opens what the process owns, hands it to the app's constructor, and
// serves what that returns until a signal arrives. The app itself — middleware,
// probes, routes — is assembled in internal/app, where the test suites can
// reach it; nothing about the shape of the service is decided here.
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

	server, err := app.New(cfg, app.Deps{
		DB:      db,
		Redis:   redisClient,
		Emailer: service.NewEmailService(cfg),
	})
	if err != nil {
		log.Fatalf("Failed to initialize the app: %v", err)
	}

	port := cfg.Server.Port
	log.Printf("Server starting on port %s", port)
	log.Printf("Environment: %s", cfg.Server.Env)

	go func() {
		if err := server.Listen(":" + port); err != nil {
			log.Fatalf("Server failed to start: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("Shutting down server...")
	if err := server.Shutdown(); err != nil {
		log.Fatalf("Server shutdown failed: %v", err)
	}

	log.Println("Server stopped gracefully")
}
