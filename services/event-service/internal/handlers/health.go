package handlers

import (
	"log"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type HealthHandler struct {
	db    *gorm.DB
	redis *redis.Client
}

// NewHealthHandler follows auth-service/internal/handlers/health_handler.go.
func NewHealthHandler(db *gorm.DB, redisClient *redis.Client) *HealthHandler {
	return &HealthHandler{db: db, redis: redisClient}
}

func (h *HealthHandler) Check(c fiber.Ctx) error {
	sqlDB, err := h.db.DB()
	if err != nil {
		log.Printf("health database handle: %v", err)
		return c.Status(fiber.StatusServiceUnavailable).Send(nil)
	}
	if err := sqlDB.Ping(); err != nil {
		log.Printf("health database ping: %v", err)
		return c.Status(fiber.StatusServiceUnavailable).Send(nil)
	}
	if err := h.redis.Ping(c.Context()).Err(); err != nil {
		log.Printf("health redis ping: %v", err)
		return c.Status(fiber.StatusServiceUnavailable).Send(nil)
	}
	return c.Send(nil)
}
