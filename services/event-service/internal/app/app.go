// Package app owns the event service's wiring: what it opens, what it builds
// from what it opened, and how all of it is released again.
//
// It exists as a package rather than as the body of the entrypoint because the
// wiring is the one thing no other test could reach. A `main` package cannot be
// imported, so while this lived in `cmd/api` every assertion about the router —
// which routes exist, in what order the middleware runs, what the error handler
// answers — had to be made against a copy of it, and a copy passes while the
// real thing drifts. `NewRouter` is that seam: the route table and middleware
// chain, constructible without a database.
//
// The entrypoint keeps only what is genuinely its own: reading configuration,
// binding a signal to a context, and deciding the process's exit code.
package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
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
// sends SIGKILL, which skips every close below.
const shutdownTimeout = 10 * time.Second

// queueSetupTimeout bounds the one advisory call the queue client makes while
// the service is starting.
const queueSetupTimeout = 5 * time.Second

// bootTimeout bounds everything New checks before it returns: the database
// connect, ping and migration, the Redis handshake, and the object store's
// client setup. None of those carries a deadline of its own, and a host that
// stops answering without refusing the connection would hold New for the OS TCP
// timeout — so /healthz never answers and an orchestrator with a liveness probe
// restart-loops a pod that has nothing wrong with it.
const bootTimeout = 30 * time.Second

// AccessLogFormat is the shape of one access log line.
//
// It is exported and named rather than written inline in NewRouter because the
// tag it uses is the kind of thing that fails in silence. Fiber v3's requestid
// middleware stores the id in the request context, not in Locals, so
// ${locals:requestid} renders an empty field forever — a log line that looks
// configured and carries nothing. Only ${requestid} works, and only because
// requestid.New registers that tag when it is constructed, which is why it is
// registered before logger.New compiles this format.
const AccessLogFormat = "[${time}] ${requestid} ${status} - ${method} ${path} (${latency})\n"

// applyTimeout bounds one result as the consumer applies it.
//
// The queue bounds a delivery by its visibility timeout; this is the tighter of
// the two, so a database call that has stopped making progress fails the
// delivery transiently — and is redelivered — rather than stopping the consumer
// for the life of the process and pinning one of the pool's connections with it.
const applyTimeout = 30 * time.Second

// RouterDeps is everything the route table needs to exist.
//
// Each is built by New from the real dependencies and by a test from fakes; the
// router consults none of them itself, so it can be constructed with no
// database, no Redis and no object store behind it.
type RouterDeps struct {
	Events *handlers.EventHandler
	Health *handlers.HealthHandler
	// Keys verifies bearer tokens on everything under /v1. It is a dependency of
	// the middleware rather than of any handler, so it cannot be folded into
	// either of the other two.
	Keys interfaces.KeyStore
}

// App is a wired service: the router, the dependencies behind it, and the
// background work that outlives a request.
type App struct {
	Server *fiber.App

	port        string
	environment string

	// loopCtx is the context every background loop runs on — the key refresher,
	// the results consumer and the reconciler — and cancelLoops is what stops
	// them. It is the app's own rather than the caller's, because Close has to be
	// able to stop them on a path where nothing else cancels anything: Serve
	// returns when its listener fails without the caller having cancelled a
	// thing, and a loop left running there is one the pool below is closed under.
	loopCtx     context.Context
	cancelLoops context.CancelFunc

	// loops are the join handles of the background work New started, each a
	// function that returns once its loop has stopped. Close waits on every one
	// of them before it releases anything, which is what keeps a loop from
	// querying a pool that has been closed underneath it.
	loops []func()

	// closeOnce guards the release below because Close is exported: a caller may
	// release the app itself, and Serve releases it again on the way out. It
	// carries the waiting with it: a caller that arrives while the release is
	// running blocks in Do until it has finished, so a Close that returns has
	// always released everything.
	closeOnce sync.Once
	// closers are the dependencies New opened, released in the reverse of that
	// order.
	closers []func()
}

// newApp builds the app around the context its background loops will run on. It
// is a function rather than two lines at the top of New so that a test can build
// an app without a database, a Redis and a queue behind it, and it is the one
// place the loop context is created: an App left without one has no loops to
// cancel and nothing for Close to wait for.
func newApp(port, environment string, ctx context.Context) *App {
	loopCtx, cancelLoops := context.WithCancel(ctx)
	return &App{
		port:        port,
		environment: environment,
		loopCtx:     loopCtx,
		cancelLoops: cancelLoops,
	}
}

// startLoop runs a loop on the app's loop context, on its own goroutine, and
// files the handle that waits for it. Every goroutine this package starts goes
// through here, so that every loop the app owns is one Close waits for — and the
// ones another package starts are filed through trackLoop, beside it.
func (a *App) startLoop(loop func(ctx context.Context)) {
	stopped := make(chan struct{})
	a.trackLoop(func() { <-stopped })

	go func() {
		defer close(stopped)
		loop(a.loopCtx)
	}()
}

// trackLoop files the join handle of a loop this package did not start — the key
// refresher and the reconciler both run their own goroutine and hand back a
// function that returns once it has stopped.
//
// It is separate from startLoop because the goroutine is not the app's to write,
// and it exists at all so that the handles are filed in one place: a loop left
// out of this list is one Close does not wait for, and the pool it queries is
// closed while it is still running.
func (a *App) trackLoop(wait func()) {
	a.loops = append(a.loops, wait)
}

// New opens every dependency the service needs, builds the service over them,
// wires the router, and starts the background work — the key refresher, the
// results consumer and the reconciler. It does not listen; Serve does that.
//
// The background work stops when the caller's context is cancelled or when Close
// is called, whichever happens first: the loops run on a context derived from
// this one, and Close cancels it itself — so an app that is released without the
// caller having cancelled anything is still released completely.
//
// Every failure returns through the caller rather than calling os.Exit from the
// middle of setup, because os.Exit skips the closes, leaving the database pool
// and the Redis client to the OS.
func New(ctx context.Context, cfg *config.Config) (*App, error) {
	app := newApp(cfg.Port, cfg.Environment, ctx)

	// One bounded context for the boot path's dependencies, for the reason the
	// constant gives. It covers the migration too: a schema change that cannot
	// finish is a boot that should fail rather than one that never reports.
	bootCtx, cancelBoot := context.WithTimeout(ctx, bootTimeout)
	defer cancelBoot()

	db, err := database.NewPostgresDB(bootCtx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("initialize database: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		// Nothing is released here, so nothing is called. The pool's closer is
		// appended on the next line — closers is still empty at this point — so
		// a Close would iterate nothing and spend the Once the real closes
		// depend on, reading as cleanup while performing none. Nor is there a
		// pool left behind: gorm hands back a *sql.DB whenever it holds one, so
		// reaching this error means the ConnPool is something else, and
		// NewPostgresDB has already made this same call successfully on its way
		// to the migration.
		return nil, fmt.Errorf("get database handle: %w", err)
	}
	app.closers = append(app.closers, func() { _ = sqlDB.Close() })

	// One Redis client for the process: the JWKS cache and the health check
	// share it. Opening a second one from the same URL doubles the connection
	// pool and gives the process two independent ways to be half-connected.
	redisClient, err := database.NewRedisClient(bootCtx, cfg.RedisURL)
	if err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize redis: %w", err)
	}
	app.closers = append(app.closers, func() { _ = redisClient.Close() })
	log.Println("connected to PostgreSQL and Redis")

	// Keys load in the background rather than on the boot path. A failure there
	// leaves the service running and rejecting tokens instead of crash-looping
	// whenever auth-service happens to start a moment later, and the first
	// lookup that misses retries immediately rather than waiting out a tick.
	//
	// Built here, where the Redis client it reads is; started further down, past
	// the last step that can fail. The note at the start call says why the two
	// are apart.
	jwksService := service.NewJWKSService(redisClient, cfg.RedisKey, cfg.JWKSURL, cfg.JWKSRefreshInterval)

	blobs, err := storage.New(bootCtx, storage.Settings{
		Endpoint:        cfg.B2EndpointURL,
		PublicEndpoint:  cfg.B2PublicEndpointURL,
		Region:          cfg.B2Region,
		AccessKeyID:     cfg.B2AccessKeyID,
		SecretAccessKey: cfg.B2SecretAccessKey,
		UploadURLTTL:    cfg.UploadURLTTL,
		MaxUploadBytes:  int64(cfg.MaxImageSizeMB) << 20,
	})
	if err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize object storage: %w", err)
	}

	// A bounded context: queue.New reads the queue's redrive policy, and that
	// read is advisory — it logs on failure and the consumer resolves it again
	// when it starts. On the boot path with no deadline, a black-holed endpoint
	// would hold New before the listener is ever bound, so /healthz never
	// answers and the orchestrator restart-loops a pod that has nothing wrong
	// with it.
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
		app.Close()
		return nil, fmt.Errorf("initialize queues: %w", err)
	}

	eventService, err := service.NewEventService(
		repository.NewEventRepository(db),
		repository.NewPhotoRepository(db),
		repository.NewPhotoFaceRepository(db),
		repository.NewProcessedResultRepository(db),
		blobs,
		queues,
		serviceSettings(cfg),
	)
	if err != nil {
		app.Close()
		return nil, fmt.Errorf("initialize event service: %w", err)
	}

	healthHandler := handlers.NewHealthHandler(cfg.ServiceName, handlers.HealthProbes{
		Database: handlers.PostgresProbe(db),
		Redis:    handlers.RedisProbe(redisClient),
		Keys:     jwksService,
	})

	app.Server = NewRouter(cfg, RouterDeps{
		Events: handlers.NewEventHandler(eventService),
		Health: healthHandler,
		Keys:   jwksService,
	})

	// The three loops below all run on the app's loop context, and each of their
	// handles is filed, so Close can cancel them and wait for them to stop before
	// it releases the pool and the Redis client they work through.
	//
	// The key refresher starts here, past the last step above that can fail, so
	// that a boot which gives up starts no background work at all. It writes the
	// cached key set through that Redis client, which is why its handle is filed
	// rather than dropped: a refresh that lands after the client is closed leaves
	// a key set that stops following a rotation, with nothing to notice it.
	app.trackLoop(jwksService.Start(app.loopCtx))

	// The results consumer runs for the life of the process. The queue owns the
	// decision to acknowledge a message and everything about redelivery, so the
	// service is handed only the outcome: it says what a result or a presence
	// means, and the transport decides what happens to the message that carried
	// it.
	//
	// Started through startLoop so that Close waits for it: a consumer that is
	// mid-handler when the pool is closed fails that delivery for a reason the
	// shutdown invented, and the message comes back.
	app.startLoop(func(ctx context.Context) {
		handle := ResultsHandler(eventService)
		if err := queues.ConsumeResults(ctx, handle); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("queue: the results consumer stopped: %v", err)
		}
	})

	// The sweeper recovers what the confirmation path can lose without losing the
	// photo: a publish that failed leaves the row `uploaded`, and this is the only
	// thing that comes back for it. Its handle is filed for the same reason the
	// other two are: a pass reads and writes the photos table, and one still
	// running against a closed pool fails every query in it as though the
	// database were down — in the loop whose whole job is to recover work that
	// nothing else comes back for.
	app.trackLoop(eventService.StartReconciler(app.loopCtx))

	return app, nil
}

// serviceSettings is the event service's slice of the configuration.
func serviceSettings(cfg *config.Config) service.ServiceSettings {
	return service.ServiceSettings{
		Bucket:                cfg.B2Bucket,
		MaxUploadBytes:        int64(cfg.MaxImageSizeMB) << 20,
		UploadURLTTL:          cfg.UploadURLTTL,
		MaxBatchSize:          cfg.MaxUploadBatch,
		UploadChecksumSigning: cfg.UploadChecksumSigning,
	}
}

// ResultsHandler builds the consumer's handler: it turns one message off the
// results queue into the call that applies it.
//
// It is a function of its own rather than a closure in the middle of New because
// what it decides is not decoration. The queue hands it whichever of the queue's
// two types a body declared, and the arm that message reaches decides what
// "applied" means for it — and, just as much, what a failure to apply it means,
// since a permanent refusal is acknowledged and acknowledging deletes the
// message. The service's own tests call ApplyResult and ApplyPresence directly
// and the queue's drive a double of this function, so this switch is the one
// place that routing lives and no test could reach it while it was a closure:
// both properties were guarded by a comment, and a comment cannot fail.
//
// The deadline is per message, and it is created here rather than around the
// loop so that one message that has stopped making progress fails its own
// delivery — and so is redelivered — instead of stopping the consumer for the
// life of the process with one of the pool's connections pinned behind it.
func ResultsHandler(eventService *service.EventService) queue.ResultHandler {
	return func(ctx context.Context, message contract.Message, _ queue.Delivery) error {
		applyCtx, cancelApply := context.WithTimeout(ctx, applyTimeout)
		defer cancelApply()

		switch {
		// A presence answers the scan's probe rather than a job: it names the
		// photo itself, and what it adds is one match for a user who registered
		// after that photo was processed. It claims nothing and moves nothing.
		case message.Presence != nil:
			return eventService.ApplyPresence(applyCtx, *message.Presence)

		// A result answers a job: it is applied against the photo its key names,
		// through the ledger that decides staleness and the lifecycle that moves
		// the row.
		case message.Result != nil:
			return eventService.ApplyResult(applyCtx, *message.Result)

		// Neither arm is set, which contract.DecodeMessage never produces: a
		// message that names no type is refused by the decoder rather than
		// delivered. Returning nil here would acknowledge a message nothing
		// applied, so the arm is an error — transient, like any failure this
		// service cannot attribute, which leaves the message where redrive can
		// collect it rather than deleting it.
		default:
			return errors.New("app: a message off the results queue carries neither a result nor a presence")
		}
	}
}

// NewRouter builds the middleware chain and the route table over handlers that
// are already constructed.
//
// The five middleware below are registered in an order that is load-bearing, and
// no other code records why:
//
//   - recover first, so a panic anywhere beneath it reaches the error handler
//     and the log instead of escaping the chain;
//   - the timeout before everything that touches a dependency, because the
//     request context carries no deadline of its own;
//   - requestid before logger, because logger compiles its format and snapshots
//     the tag registry as it is constructed — the other way round renders an
//     empty request-id field in every line, with no panic and nothing else to
//     notice it;
//   - CORS before the token check, so a preflight, which carries no
//     Authorization header, is answered rather than refused as unauthenticated.
//
// That snapshot is also why this function is not a pure function of its
// arguments: the tag registry is process-wide, so the first NewRouter in a
// process sees the tags fiber left, and every later one sees whatever the
// earlier ones registered. The service builds one router and is unaffected; a
// test that asserts on a log line is not, which is why
// TestTheAccessLogLineCarriesTheRequestID runs in a process of its own.
//
// All of which is why this is a function a test can call rather than a sequence
// buried in the entrypoint.
func NewRouter(cfg *config.Config, deps RouterDeps) *fiber.App {
	// The three fields below are all required, and the compiler cannot say so:
	// Keys is an interface and the two handlers are pointers, so a RouterDeps
	// with one of them missing compiles, boots and answers 500 to whole routes.
	// A nil key store panics on the first request carrying a token ("call on a
	// nil interface"); a nil event handler panics on every /v1 request that gets
	// as far as the service call; a nil health handler panics on /health and
	// still answers 200 on /healthz, because Live reads nothing off the receiver
	// — so the probe a deployment restarts on reports a healthy process the whole
	// time. Each panic below turns that into a failure where the router is built.
	if deps.Keys == nil {
		panic("app: RouterDeps.Keys is required, since every route under /v1 verifies its token against it")
	}
	if deps.Events == nil {
		panic("app: RouterDeps.Events is required, since it serves every route under /v1")
	}
	if deps.Health == nil {
		panic("app: RouterDeps.Health is required, since it serves /healthz and /health")
	}

	app := fiber.New(fiber.Config{
		AppName:      "Event Microservice",
		ErrorHandler: CustomErrorHandler,
	})
	app.Use(RecoverMiddleware())
	// Before everything that touches a dependency: the request context carries
	// no deadline of its own, so without this a stalled read has nothing to stop
	// it and the connection behind it is never released.
	app.Use(middleware.RequestTimeout())
	app.Use(requestid.New())
	app.Use(logger.New(logger.Config{Format: AccessLogFormat}))
	// Before the routes that need a token: a preflight carries no Authorization
	// header, so the CORS handler answers it and stops the chain. Registered
	// after the JWT middleware, every preflight would be refused as
	// unauthenticated and the browser would report a CORS error instead.
	app.Use(middleware.ConfigureCORS(cfg.FrontendURL))

	// Liveness and readiness are different questions: /healthz answers whether
	// the process is up, and /health whether it can serve, so a dependency's bad
	// minute does not get every replica restarted.
	app.Get("/healthz", deps.Health.Live)
	app.Get("/health", deps.Health.Check)

	// The service's own prefix, composed with the edge's. Caddy publishes this
	// service under /api/events and strips that prefix, so these routes answer at
	// /api/events/v1/... from outside and at /v1/... on the port itself. The
	// "events" segment deliberately lives on the edge's side alone: carrying it
	// here as well is what made the published path /api/events/api/v1/events,
	// where the client had to know both prefixes and send one through the other.
	api := app.Group("/v1")
	api.Use(middleware.JWT(deps.Keys))

	// The gate on a route is the whole of the rule for that route. No method
	// behind these takes a caller or decides for itself who may call it, so a
	// write registered without RequireAdmin is a hole rather than a redundancy —
	// which is why the smoke tier pins the routes that carry it instead of
	// trusting this list to stay right.
	//
	// The line between the two groups is whether the rule needs a row. "Is this
	// caller an administrator?" is answerable from the token alone, so it is
	// asked here; "which events and photos may they see?" depends on what is in
	// the database, so those routes admit any authenticated caller and the
	// service narrows what it returns.
	api.Post("/", middleware.RequireAdmin(), deps.Events.Create)
	api.Get("/", deps.Events.List)
	// Before /:eventID, or "limits" would be read as an event id.
	api.Get("/limits", middleware.RequireAdmin(), deps.Events.Limits)
	api.Get("/:eventID", deps.Events.Get)
	api.Delete("/:eventID", middleware.RequireAdmin(), deps.Events.Delete)
	api.Post("/:eventID/uploads", middleware.RequireAdmin(), deps.Events.RequestUploads)
	api.Post("/:eventID/cover", middleware.RequireAdmin(), deps.Events.RequestCover)
	api.Post("/:eventID/cover/complete", middleware.RequireAdmin(), deps.Events.CompleteCover)
	// Static segments before the dynamic photo id, so "stale" is never read as
	// one.
	api.Get("/:eventID/photos", deps.Events.ListPhotos)
	// An administrator's route, though it is a read: it reports what changed in
	// an event while an upload is in flight, and only an administrator uploads.
	api.Get("/:eventID/photos/stale", middleware.RequireAdmin(), deps.Events.StalePhotos)
	api.Post("/:eventID/photos/:photoID/complete", middleware.RequireAdmin(), deps.Events.CompleteUpload)

	return app
}

// Serve listens on the configured port, blocks until ctx is cancelled or the
// listener fails, and shuts down gracefully. It releases everything New opened
// before it returns, on every path.
//
// The release is a sequence rather than a list of closes, and Close is where it
// lives: it cancels the context the background loops run on, waits for each of
// them to have stopped, and only then closes the pool and the Redis client.
// Closing the pool under a loop instead — the order this had while the loops
// could not be stopped or joined — fails whatever that loop was in the middle of
// against a database that no longer exists: for the consumer, a delivery that
// had nothing wrong with it, left for redelivery for a reason the shutdown
// invented. The context cancelled there is the app's own, so the path where the
// caller cancels nothing — a listener that never came up — stops the loops too,
// rather than waiting on a context no one is going to cancel.
func (a *App) Serve(ctx context.Context) error {
	defer a.Close()

	// Listen reports its failure on a channel instead of calling log.Fatalf from
	// a goroutine, which would exit the process without unwinding the closes.
	serveErr := make(chan error, 1)
	go func() { serveErr <- a.Server.Listen(":" + a.port) }()
	log.Printf("event service listening on :%s (%s)", a.port, a.environment)

	select {
	case err := <-serveErr:
		return fmt.Errorf("listen: %w", err)
	case <-ctx.Done():
		log.Println("event service shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := a.Server.ShutdownWithContext(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}

	// Released here rather than left to the defer alone, because the line below
	// is a claim about the process and the deferred release has not happened when
	// it is written — a loop can still be finishing what the cancellation caught
	// it in the middle of. Close is idempotent, so the defer still covers the two
	// returns above.
	a.Close()

	log.Println("event service stopped")
	return nil
}

// Close stops the background work New started and releases the dependencies it
// opened, in the reverse of the order they were started or opened. Serve calls
// it; a caller that never serves must call it itself.
//
// The loops go first, and each is waited for: the reconciler, the key refresher
// and the results consumer all read and write through the pool and the Redis
// client released below, so a loop still running when those close is a query
// failing against a dependency that is gone. The cancellation comes first for
// the same reason it belongs here at all — waiting on a loop whose context is
// still alive is waiting for a loop with no reason to stop, and on Serve's
// listener-failure path nothing else cancels anything.
//
// What it does not do is finish a delivery the cancellation caught in flight: a
// consumer's per-message context is derived from the loop's, so a message
// received at the moment of shutdown fails as an ordinary transient error and is
// left for redelivery. That is the queue package's own rule for a cancelled
// poll, and it is harmless — ApplyResult is idempotent and the ledger admits the
// retry. What this ordering removes is the redelivery the shutdown invented: a
// write that was going to succeed, failing because the pool closed under it.
//
// It is idempotent and safe to call twice: the release runs once, under a
// sync.Once. A caller that arrives while it is still running waits in Do rather
// than returning past it, so "Close returned" always means the loops have
// stopped and the pool is closed — the deferred release in Serve and a caller's
// own cleanup can race each other and both learn the truth.
func (a *App) Close() {
	a.closeOnce.Do(func() {
		a.cancelLoops()
		for _, wait := range a.loops {
			wait()
		}
		for _, closer := range slices.Backward(a.closers) {
			closer()
		}
	})
}

// RecoverMiddleware turns a panic into a logged 500.
//
// A recovered panic is the one failure with no other witness: fiber converts it
// to an error and hands it to the ErrorHandler, which answers a 500 that carries
// none of it — and the middleware's default configuration drops the stack on the
// way, so the panic value and the line it happened on reach nobody. The default
// handler writes to stderr; this writes through the logger everything else uses,
// so a panic lands beside the request that caused it.
func RecoverMiddleware() fiber.Handler {
	return recover.New(recover.Config{
		EnableStackTrace: true,
		StackTraceHandler: func(_ fiber.Ctx, e any) {
			log.Printf("panic: %v\n%s", e, debug.Stack())
		},
	})
}

// CustomErrorHandler keeps every response on one contract. Fiber's default
// handler answers unmatched routes and recovered panics as text/plain, so
// without this the service emits JSON for a route's own errors and plain text
// for everything around them.
func CustomErrorHandler(c fiber.Ctx, err error) error {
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
