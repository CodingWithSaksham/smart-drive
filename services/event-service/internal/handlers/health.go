package handlers

import (
	"context"
	"log"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// pingTimeout bounds each dependency check. A probe that can hang is worse than
// one that fails: the orchestrator's own timeout kills it and reports nothing at
// all, which is indistinguishable from a process that is not listening.
const pingTimeout = 2 * time.Second

// keyCounter reports how many token-verification keys are cached.
//
// It is declared here, next to the one consumer that needs it, rather than added
// to interfaces.KeyStore: the middleware never asks this question, and widening a
// contract for a caller that does not use it would make every fake implement it.
type keyCounter interface {
	KeysCached(ctx context.Context) (int, error)
}

// HealthProbes are the checks readiness runs, separated from how they are built
// so a test can describe a dependency that fails without needing one.
type HealthProbes struct {
	Database func(ctx context.Context) error
	Redis    func(ctx context.Context) error
	Keys     keyCounter
}

// PostgresProbe checks the connection pool answers, within pingTimeout.
func PostgresProbe(db *gorm.DB) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		sqlDB, err := db.DB()
		if err != nil {
			return err
		}

		// The deadline is applied here rather than taken from the caller: a
		// request context has none, so a hung socket would hold the probe open
		// until the orchestrator killed it — which reports nothing at all, and
		// reads exactly like a process that is not listening.
		ctx, cancel := context.WithTimeout(ctx, pingTimeout)
		defer cancel()

		return sqlDB.PingContext(ctx)
	}
}

// RedisProbe checks the Redis connection answers, within pingTimeout.
func RedisProbe(client *redis.Client) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, pingTimeout)
		defer cancel()
		return client.Ping(ctx).Err()
	}
}

type HealthHandler struct {
	serviceName string
	probes      HealthProbes
}

func NewHealthHandler(serviceName string, probes HealthProbes) *HealthHandler {
	return &HealthHandler{serviceName: serviceName, probes: probes}
}

/*
Live answers whether the process is running at all.

GET /healthz

It checks nothing else on purpose. A liveness probe that fails when a dependency
is briefly unreachable restarts every replica of a service that was working, and
turns one dependency's bad minute into an outage of this one.

Returns:

	200: the process is serving
*/
func (h *HealthHandler) Live(c fiber.Ctx) error {
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "alive"})
}

/*
Check answers whether this instance can serve a request.

GET /health

It reports the state of everything a request needs and answers 503 when any of
them is unusable, so a load balancer stops sending traffic here instead of
sending it to a replica that will fail it.

The failure text names the dependency; the underlying error is logged and never
returned, because this route is unauthenticated and a driver error carries hosts,
keys and schema.

Returns:

	200: every dependency answered
	503: at least one did not
*/
func (h *HealthHandler) Check(c fiber.Ctx) error {
	health := fiber.Map{
		"status":    "healthy",
		"service":   h.serviceName,
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	if err := h.probes.Database(c.Context()); err != nil {
		log.Printf("health: database unreachable: %v", err)
		health["status"] = "unhealthy"
		health["database"] = "disconnected"
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	}
	health["database"] = "connected"

	if err := h.probes.Redis(c.Context()); err != nil {
		log.Printf("health: redis unreachable: %v", err)
		health["status"] = "unhealthy"
		health["redis"] = "disconnected"
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	}
	health["redis"] = "connected"

	// Keys are their own concern rather than folded into the Redis check: a
	// reachable Redis holding no key set leaves this service unable to
	// authenticate anything, and a ping cannot tell the difference.
	// Bounded like the other two. A Redis that answers PING and then stalls on
	// the hash leaves this check running to the client's own read timeout, and a
	// probe that outlives its documented bound is killed by the orchestrator and
	// reports nothing — which is what the bound exists to prevent.
	keysCtx, cancelKeys := context.WithTimeout(c.Context(), pingTimeout)
	defer cancelKeys()

	cached, err := h.probes.Keys.KeysCached(keysCtx)
	switch {
	case err != nil:
		log.Printf("health: key store unreadable: %v", err)
		health["status"] = "unhealthy"
		health["keys"] = "unreadable"
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	case cached == 0:
		health["status"] = "unhealthy"
		health["keys"] = "none cached"
		return c.Status(fiber.StatusServiceUnavailable).JSON(health)
	default:
		health["keys"] = "cached"
	}

	return c.Status(fiber.StatusOK).JSON(health)
}
