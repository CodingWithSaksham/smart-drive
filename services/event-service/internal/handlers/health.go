package handlers

import (
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
	"time"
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
	health := fiber.Map{"status": "healthy", "service": "event-service", "timestamp": time.Now().Format(time.RFC3339)}
	sqlDB, err := h.db.DB()
	if err != nil || sqlDB.Ping() != nil {
		health["status"] = "unhealthy"
		health["database"] = "disconnected"
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	}
	health["database"] = "connected"
	if err := h.redis.Ping(c.Context()).Err(); err != nil {
		health["status"] = "unhealthy"
		health["redis"] = "disconnected"
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	}
	health["redis"] = "connected"
	return c.JSON(health)
}
