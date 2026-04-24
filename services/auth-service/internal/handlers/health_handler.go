package handlers

import (
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

type HealthHandler struct {
	db    *gorm.DB
	redis *redis.Client
}

/*
NewHealthHandler creates the health-check handler.

Args:

	db    (*gorm.DB):      GORM database instance.
	redis (*redis.Client): Redis client.

Returns:

	*HealthHandler: Initialized health handler.
*/
func NewHealthHandler(db *gorm.DB, redis *redis.Client) *HealthHandler {
	return &HealthHandler{db: db, redis: redis}
}

/*
Check responds with the liveness status of downstream dependencies.

GET /health

Returns:

	200: {"status":"healthy","database":"connected","redis":"connected","timestamp":"..."}
	503: Service unavailable when DB or Redis is unreachable.
*/
func (h *HealthHandler) Check(c fiber.Ctx) error {
	health := fiber.Map{
		"status":    "healthy",
		"timestamp": time.Now().Format(time.RFC3339),
	}

	sqlDB, err := h.db.DB()
	if err != nil || sqlDB.Ping() != nil {
		health["status"] = "unhealthy"
		health["database"] = "disconnected"
		if err != nil {
			health["error"] = err.Error()
		}
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	}
	health["database"] = "connected"

	if err := h.redis.Ping(c.Context()).Err(); err != nil {
		health["status"] = "unhealthy"
		health["redis"] = "disconnected"
		health["error"] = err.Error()
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	}
	health["redis"] = "connected"

	return c.Status(fiber.StatusOK).JSON(health)
}
