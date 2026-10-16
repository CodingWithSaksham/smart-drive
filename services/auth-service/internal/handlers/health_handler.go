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

// HealthProbes are the checks readiness runs, separated from how they are built
// so a test can describe a dependency that fails without needing one.
type HealthProbes struct {
	Database func(ctx context.Context) error
	Redis    func(ctx context.Context) error
}

// missingProbe is the failure a dependency with no check reports. The type is
// what the readiness log renders — %T, never the text — and it says the handler
// was assembled without a check for this dependency, which the operator has to
// tell apart from the dependency having refused us.
type missingProbe string

func (e missingProbe) Error() string { return "no " + string(e) + " check is configured" }

/*
PostgresProbe checks the connection pool answers, within pingTimeout.

Args:

	db (*gorm.DB): GORM database instance.

Returns:

	func(ctx context.Context) error: A check that reports the pool unusable.
*/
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

/*
RedisProbe checks the Redis connection answers, within pingTimeout.

Args:

	client (*redis.Client): Redis client.

Returns:

	func(ctx context.Context) error: A check that reports the client unusable.
*/
func RedisProbe(client *redis.Client) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, pingTimeout)
		defer cancel()

		return client.Ping(ctx).Err()
	}
}

// HealthHandler serves liveness and readiness. It holds the checks as functions
// rather than as a database handle, so a test can describe a dependency that
// fails without needing one.
type HealthHandler struct {
	serviceName string
	probes      HealthProbes
}

/*
NewHealthHandler creates the health-check handler.

Args:

	serviceName (string):       Name of this service, for the log lines.
	probes      (HealthProbes): The checks readiness runs.

Returns:

	*HealthHandler: Initialized health handler.
*/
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

	200: the process is serving.
*/
func (h *HealthHandler) Live(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
}

/*
Check answers whether this instance can serve a request.

GET /ready
GET /health

It reports whether everything a request needs can be used right now and answers
503 when any of it cannot, so a load balancer stops sending traffic here instead
of sending it to a replica that will fail it. A dependency with no check at all
counts as one that cannot be used: HealthProbes is a plain struct, so describing
one dependency and forgetting the other compiles, and the question this route
answers is whether every dependency is usable — not whether anyone remembered to
configure it. /health is routed to this same handler as an alias for it, so the
two names cannot disagree.

The body names no dependency and carries no error: this route is unauthenticated,
so it would tell an anonymous caller which stores this service keeps and where
they are — a driver's error carries hosts, users and schema. The failure is
logged for the operator instead, by name and by type, never by its text.

Returns:

	200: every dependency answered.
	503: at least one did not, or was never given a check.
*/
func (h *HealthHandler) Check(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")

	if h.probes.Database == nil {
		return h.unreachable(c, "database", missingProbe("database"))
	}
	if err := h.probes.Database(c.Context()); err != nil {
		return h.unreachable(c, "database", err)
	}

	if h.probes.Redis == nil {
		return h.unreachable(c, "redis", missingProbe("redis"))
	}
	if err := h.probes.Redis(c.Context()); err != nil {
		return h.unreachable(c, "redis", err)
	}

	return c.Status(fiber.StatusOK).JSON(fiber.Map{"status": "ok"})
}

// unreachable logs which dependency failed and what kind of failure it was, and
// answers 503 with the one word any caller may have.
//
// It renders the error's type and never the error's text. A driver's connect
// error is built from the connection config, so its text names the host, the
// user and sometimes the password — and this is the one route in the service
// where a driver error is guaranteed to occur, on a request anyone can send.
// The type is the operator's whole answer: "the database refused us" from "the
// probe itself is broken" is the distinction the line exists to make.
func (h *HealthHandler) unreachable(c fiber.Ctx, dependency string, err error) error {
	log.Printf("%s: readiness: %s unreachable: %T", h.serviceName, dependency, err)
	return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"status": "unavailable"})
}
