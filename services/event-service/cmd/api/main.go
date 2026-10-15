// Command api is the event service's entrypoint.
//
// Everything the process is made of lives in internal/app, because a `main`
// package cannot be imported and so nothing else could ever assert what this
// service wires up. What is left here is the part that is genuinely the
// entrypoint's own: read configuration, turn signals into a context, and decide
// the process's exit code.
package main

import (
	"context"
	"fmt"
	"log"
	"os/signal"
	"syscall"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
)

func main() {
	// The signal handling lives here rather than in app, so app can be handed a
	// context by anything — including a test, which otherwise has no way to stop
	// a wiring path that waits for a signal it cannot send itself.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx); err != nil {
		log.Fatalf("event service: %v", err)
	}
}

// run owns the whole lifecycle so that every failure returns through main
// instead of calling os.Exit from the middle of setup — os.Exit skips the
// deferred closes, leaving the database pool and the Redis client to the OS.
func run(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	service, err := app.New(ctx, cfg)
	if err != nil {
		return err
	}

	return service.Serve(ctx)
}
