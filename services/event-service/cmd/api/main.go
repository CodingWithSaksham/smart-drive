package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/queue"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/storage"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/recover"
	"github.com/gofiber/fiber/v3/middleware/requestid"
)

// shutdownTimeout bounds how long in-flight requests get to finish. Without it
// a held keep-alive connection keeps the process alive until the orchestrator
// sends SIGKILL, which skips every deferred Close below.
const shutdownTimeout = 10 * time.Second

// queueSetupTimeout bounds the one advisory call the queue client makes while
// the service is starting.
const queueSetupTimeout = 5 * time.Second

// bootTimeout bounds everything the process checks before it starts listening:
// the database connect, ping and migration, the Redis handshake, and the object
// store's client setup. None of those carries a deadline of its own, and a host
// that stops answering without refusing the connection would hold run() for the
// OS TCP timeout — so /healthz never answers and an orchestrator with a liveness
// probe restart-loops a pod that has nothing wrong with it.
const bootTimeout = 30 * time.Second

// applyTimeout bounds one result as the consumer applies it.
//
// The queue bounds a delivery by its visibility timeout; this is the tighter of
// the two, so a database call that has stopped making progress fails the
// delivery transiently — and is redelivered — rather than stopping the consumer
// for the life of the process and pinning one of the pool's connections with it.
const applyTimeout = 30 * time.Second

func main() {
	// The signal handling lives here rather than in run, so run can be handed a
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

	// One bounded context for the boot path's dependencies, for the reason the
	// constant gives. It covers the migration too: a schema change that cannot
	// finish is a boot that should fail rather than one that never reports.
	bootCtx, cancelBoot := context.WithTimeout(ctx, bootTimeout)
	defer cancelBoot()

	db, err := database.NewPostgresDB(bootCtx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("initialize database: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("get database handle: %w", err)
	}
	defer func() { _ = sqlDB.Close() }()

	// One Redis client for the process: the JWKS cache and the health check
	// share it. Opening a second one from the same URL doubles the connection
	// pool and gives the process two independent ways to be half-connected.
	redisClient, err := database.NewRedisClient(bootCtx, cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("initialize redis: %w", err)
	}
	defer func() { _ = redisClient.Close() }()
	log.Println("connected to PostgreSQL and Redis")

	// Keys load in the background rather than on the boot path. A failure here
	// leaves the service running and rejecting tokens instead of crash-looping
	// whenever auth-service happens to start a moment later, and the first
	// lookup that misses retries immediately rather than waiting out a tick.
	jwksService := service.NewJWKSService(redisClient, cfg.RedisKey, cfg.JWKSURL, cfg.JWKSRefreshInterval)
	jwksService.Start(ctx)

	blobs, err := storage.New(bootCtx, storage.Settings{
		Endpoint:        cfg.B2EndpointURL,
		Region:          cfg.B2Region,
		AccessKeyID:     cfg.B2AccessKeyID,
		SecretAccessKey: cfg.B2SecretAccessKey,
		UploadURLTTL:    cfg.UploadURLTTL,
		MaxUploadBytes:  int64(cfg.MaxImageSizeMB) << 20,
	})
	if err != nil {
		return fmt.Errorf("initialize object storage: %w", err)
	}

	// A bounded context: queue.New reads the queue's redrive policy, and that
	// read is advisory — it logs on failure and the consumer resolves it again
	// when it starts. On the boot path with no deadline, a black-holed endpoint
	// would hold run() before app.Listen, so /healthz never answers and the
	// orchestrator restart-loops a pod that has nothing wrong with it.
	queueCtx, cancelQueue := context.WithTimeout(ctx, queueSetupTimeout)
	defer cancelQueue()

	queues, err := queue.New(queueCtx, queue.Settings{
		Endpoint:          cfg.SQSEndpointURL,
		Region:            cfg.SQSRegion,
		JobQueueURL:       cfg.SQSJobQueueURL,
		ResultsQueueURL:   cfg.SQSResultsQueueURL,
		WaitTimeSeconds:   cfg.SQSWaitTimeSeconds,
		VisibilityTimeout: cfg.SQSVisibilityTimeout,
	})
	if err != nil {
		return fmt.Errorf("initialize queues: %w", err)
	}

	eventService, err := service.NewEventService(
		repository.NewEventRepository(db),
		repository.NewPhotoRepository(db),
		repository.NewPhotoFaceRepository(db),
		repository.NewProcessedResultRepository(db),
		blobs,
		queues,
		service.ServiceSettings{
			Bucket:         cfg.B2Bucket,
			MaxUploadBytes: int64(cfg.MaxImageSizeMB) << 20,
			UploadURLTTL:   cfg.UploadURLTTL,
			MaxBatchSize:   cfg.MaxUploadBatch,
		},
	)
	if err != nil {
		return fmt.Errorf("initialize event service: %w", err)
	}

	app := fiber.New(fiber.Config{
		AppName:      "Event Microservice",
		ErrorHandler: customErrorHandler,
	})
	app.Use(recoverMiddleware())
	// Before everything that touches a dependency: the request context carries
	// no deadline of its own, so without this a stalled read has nothing to stop
	// it and the connection behind it is never released.
	app.Use(middleware.RequestTimeout())
	app.Use(requestid.New())
	// ${requestid} is a tag requestid.New registers with the logger; it is not a
	// local, so ${locals:requestid} would silently render an empty field.
	app.Use(logger.New(logger.Config{
		Format: "[${time}] ${requestid} ${status} - ${method} ${path} (${latency})\n",
	}))
	// Before the routes that need a token: a preflight carries no Authorization
	// header, so the CORS handler answers it and stops the chain. Registered
	// after the JWT middleware, every preflight would be refused as
	// unauthenticated and the browser would report a CORS error instead.
	app.Use(middleware.ConfigureCORS(cfg.FrontendURL))

	// The results consumer runs for the life of the process. The queue owns the
	// decision to acknowledge a message and everything about redelivery, so the
	// service is handed only the outcome: it says what a result means, and the
	// transport decides what happens to the message that carried it.
	go func() {
		handle := func(ctx context.Context, result contract.Result, _ queue.Delivery) error {
			// Bounded per message. The database calls underneath run on the
			// process context otherwise, and this loop is the only place they do:
			// the request path has the timeout middleware and the sweeper has its
			// own pass bound.
			applyCtx, cancelApply := context.WithTimeout(ctx, applyTimeout)
			defer cancelApply()

			return eventService.ApplyResult(applyCtx, result)
		}
		if err := queues.ConsumeResults(ctx, handle); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("queue: the results consumer stopped: %v", err)
		}
	}()

	// The sweeper recovers what the confirmation path can lose without losing the
	// photo: a publish that failed leaves the row `uploaded`, and this is the only
	// thing that comes back for it.
	eventService.StartReconciler(ctx)

	healthHandler := handlers.NewHealthHandler(cfg.ServiceName, handlers.HealthProbes{
		Database: handlers.PostgresProbe(db),
		Redis:    handlers.RedisProbe(redisClient),
		Keys:     jwksService,
	})
	// Liveness and readiness are different questions: /healthz answers whether
	// the process is up, and /health whether it can serve, so a dependency's bad
	// minute does not get every replica restarted.
	app.Get("/healthz", healthHandler.Live)
	app.Get("/health", healthHandler.Check)

	eventHandler := handlers.NewEventHandler(eventService)
	// The service's own prefix, composed with the edge's. Caddy publishes this
	// service under /api/events and strips that prefix, so these routes answer at
	// /api/events/v1/... from outside and at /v1/... on the port itself. The
	// "events" segment deliberately lives on the edge's side alone: carrying it
	// here as well is what made the published path /api/events/api/v1/events,
	// where the client had to know both prefixes and send one through the other.
	api := app.Group("/v1")
	api.Use(middleware.JWT(jwksService))

	api.Post("/", eventHandler.Create)
	api.Get("/", eventHandler.List)
	api.Get("/:eventID", eventHandler.Get)
	api.Delete("/:eventID", eventHandler.Delete)
	api.Post("/:eventID/uploads", eventHandler.RequestUploads)
	// Static segments before the dynamic photo id, so "stale" is never read as
	// one.
	api.Get("/:eventID/photos", eventHandler.ListPhotos)
	api.Get("/:eventID/photos/stale", eventHandler.StalePhotos)
	api.Post("/:eventID/photos/:photoID/complete", eventHandler.CompleteUpload)

	// Listen reports its failure on a channel instead of calling log.Fatalf from
	// a goroutine, which would exit the process without unwinding run's defers.
	serveErr := make(chan error, 1)
	go func() { serveErr <- app.Listen(":" + cfg.Port) }()
	log.Printf("event service listening on :%s (%s)", cfg.Port, cfg.Environment)

	select {
	case err := <-serveErr:
		return fmt.Errorf("listen: %w", err)
	case <-ctx.Done():
		log.Println("event service shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := app.ShutdownWithContext(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}

	log.Println("event service stopped")
	return nil
}

// recoverMiddleware turns a panic into a logged 500.
//
// A recovered panic is the one failure with no other witness: fiber converts it
// to an error and hands it to the ErrorHandler, which answers a 500 that carries
// none of it — and the middleware's default configuration drops the stack on the
// way, so the panic value and the line it happened on reach nobody. The default
// handler writes to stderr; this writes through the logger everything else uses,
// so a panic lands beside the request that caused it.
func recoverMiddleware() fiber.Handler {
	return recover.New(recover.Config{
		EnableStackTrace: true,
		StackTraceHandler: func(_ fiber.Ctx, e any) {
			log.Printf("panic: %v\n%s", e, debug.Stack())
		},
	})
}

// customErrorHandler keeps every response on one contract. Fiber's default
// handler answers unmatched routes and recovered panics as text/plain, so
// without this the service emits JSON for a route's own errors and plain text
// for everything around them.
func customErrorHandler(c fiber.Ctx, err error) error {
	code := fiber.StatusInternalServerError
	message := "Internal Server Error"

	if e, ok := err.(*fiber.Error); ok {
		code = e.Code
		message = e.Message
	} else {
		// Everything that is not a route's own error — a recovered panic above
		// all — is answered with a 500 that carries none of the real error, so
		// without this line the failure would reach nobody: the response is the
		// only other place it appears, and it deliberately says nothing.
		log.Printf("unhandled error: %v", err)
	}

	return utils.ErrorResponse(c, code, fmt.Sprintf("%d", code), message)
}
