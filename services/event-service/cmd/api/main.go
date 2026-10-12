package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/signal"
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

	db, err := database.NewPostgresDB(cfg.DatabaseURL)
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
	redisClient, err := database.NewRedisClient(cfg.RedisURL)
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

	blobs, err := storage.New(ctx, storage.Settings{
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
	app.Use(recover.New())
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
			return eventService.ApplyResult(ctx, result)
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
	api := app.Group("/api/v1/events")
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
	}

	return utils.ErrorResponse(c, code, fmt.Sprintf("%d", code), message)
}
