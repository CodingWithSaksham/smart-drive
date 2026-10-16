package middleware

import (
	"context"
	"time"

	"github.com/gofiber/fiber/v3"
)

// requestTimeout bounds one request end to end.
//
// It exists because the request context has no deadline of its own: fiber v3's
// Ctx.Context() returns a plain context.Background() unless something installs
// one, and nothing did. Every call downstream — the repositories as much as the
// object store — then ran unbounded, so a dependency that accepted a connection
// and stalled would pin the handler goroutine and its database connection for
// good. With the pool capped at 25, enough of those stop the service answering
// anything at all.
//
// Generous rather than tight: it is a backstop against a hang, not a latency
// budget. A batch of presigns is local computation, and the event cleanup is one
// batched request rather than one per object.
const requestTimeout = 30 * time.Second

/*
RequestTimeout gives every request a deadline.

Registered before the routes, so the context the handlers and the repositories
receive already carries one.

Returns:

	fiber.Handler: Configured timeout middleware
*/
func RequestTimeout() fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.Context(), requestTimeout)
		defer cancel()

		c.SetContext(ctx)
		return c.Next()
	}
}
