package smoke_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// stack is the service under test, wired by the binary's own code path.
type stack struct {
	// router is the real route table. Requests go through it rather than through
	// a socket: what these tiers check is the service's behaviour, and binding a
	// port would add a source of flakiness — a collision with whatever else is on
	// the machine — without testing anything the router does not already do.
	router *fiber.App

	keys *jwksStub

	// release stops the service and the key endpoint it was booted against, and
	// it is the package's to call rather than a test's: both outlive whichever
	// test booted them. It cancels first and closes after, in that order — the
	// pool must not be closed underneath a consumer that is still draining a
	// message, which would fail a delivery that had nothing wrong with it — and
	// the endpoint last, once nothing is fetching from it. The cancel-then-close
	// half is not this function's to get right any more: Close stops the loops and
	// waits for them before it releases anything, so the explicit cancel above it
	// is what the service was booted on rather than what keeps the ordering.
	release func()
}

// bootNeeds is what app.New itself requires, and so what every tier that reaches
// it needs.
//
// Postgres, Redis and the key endpoint are what the service is built on. The
// bucket name and the two queue URLs are not dependencies of the probes tier —
// nothing under /healthz or /health reads or writes a bucket or a queue — but
// they are not optional either: config.Load refuses to start a service with no
// bucket to presign into and no queue to publish to, and queue.New refuses an
// empty queue URL, so app.New does not return without them. They are names, not
// services, and nothing has to be listening at either one — which is what lets
// the probes tier run with no LocalStack anywhere.
var bootNeeds = []string{
	"DATABASE_URL", "REDIS_URL", "B2_BUCKET",
	"SQS_JOB_QUEUE_URL", "SQS_RESULTS_QUEUE_URL",
}

// localStackNeeds is where the object store and the queues actually are. Only
// the golden tier needs them: it puts real bytes through the store and publishes
// a real job to the queue, and the probes tier does neither.
//
// B2_ENDPOINT_URL is the one whose absence fails worst. Without it the SDK does
// not fail fast — it falls through to the real AWS endpoints and stalls trying to
// fetch an instance role off IMDS, so the upload fails after a timeout with an
// error naming credentials rather than the missing endpoint. Skipping is a better
// answer than that error, and a message that names the variable is a better
// answer than both.
var localStackNeeds = []string{"B2_ENDPOINT_URL", "SQS_ENDPOINT_URL"}

// smokeCacheKey is the Redis key this run's key set is cached under: the name
// the service is configured with, scoped by a value nothing else can have.
// bootStack gives the reasoning — it is what makes the readiness wait a wait for
// this run's keys rather than for whichever run last happened to use the shared
// name. Nothing reads it but config.Load, and the hash expires on the service's
// own TTL.
var smokeCacheKey = "auth:jwks:smoke:" + uuid.NewString()

// The package boots the service once and hands the same one to both tiers that
// need it. They used to boot their own, which paid twice for the same connection
// pools, the same pairs of long-lived background goroutines and the same ~90
// statement migration — for two tests that do not touch each other: the probes
// tier reads /healthz and /health and nothing else, and the golden tier deletes
// the event it created. So the boot belongs to the package rather than to a test,
// and it is released by TestMain once every test has had it.
var (
	stackOnce sync.Once
	booted    bootResult
)

// bootResult is the package's service, or why there is none: a requirement the
// environment does not meet (which skips) or a boot that ran and failed (which
// does not), which the two tiers have to tell apart.
type bootResult struct {
	stack *stack
	// absent names the variable that was required and is not set.
	absent string
	// err is a boot failure against dependencies that were there.
	err error
}

// startStack returns the package's service, booting it the way cmd/api does —
// config.Load, then app.New — against the compose test profile's dependencies,
// and waiting for none of the background work New starts.
//
// It skips rather than fails when the environment does not have what the boot
// needs, which is how a bare `go test ./...` runs it on a host with no stack up
// and how CI runs it with one.
func startStack(t *testing.T) *stack {
	t.Helper()

	// Booted by whichever tier asks first, on that tier's *testing.T: config.Load
	// and app.New report their failures through it, and a requirement that is
	// unmet is recorded rather than fatal, because the *other* tier may still be
	// able to run — and if it is, this one is the only test that should skip.
	stackOnce.Do(func() { booted = bootStack(t) })

	switch {
	case booted.absent != "":
		t.Skipf("%s is not set — this runs under the compose test profile", booted.absent)
	case booted.err != nil:
		t.Fatalf("app.New against the compose stack: %v", booted.err)
	}
	return booted.stack
}

// requireLocalStack skips the golden tier where the overrides that point the
// object store and the queues at LocalStack are absent, since its upload would
// otherwise be signed against real AWS.
//
// It is checked by the tier that needs it rather than folded into startStack,
// because the probes tier runs without it: a requirement one tier has and the
// other does not is what the two rows of the README's tier table describe.
func requireLocalStack(t *testing.T) {
	t.Helper()

	if absent := testutil.Missing(localStackNeeds...); absent != "" {
		t.Skipf("%s is not set — the golden tier uploads through the object store and publishes to the queue, so it runs only where both point at LocalStack", absent)
	}
}

// TestMain releases the one service this package booted, after the last test
// that could have been using it.
func TestMain(m *testing.M) {
	code := m.Run()

	if booted.stack != nil {
		booted.stack.release()
	}
	os.Exit(code)
}

// bootStack opens the service and the key endpoint it fetches from.
func bootStack(t *testing.T) bootResult {
	t.Helper()

	if absent := testutil.Missing(bootNeeds...); absent != "" {
		return bootResult{absent: absent}
	}

	// The key endpoint the service fetches from. It is this test's own server
	// rather than auth-service: the compose test profile does not run auth-
	// service at all, and standing one up would test that service's startup
	// rather than this one's key handling.
	keys := newJWKSStub(t)
	t.Setenv("JWKS_URL", keys.server.URL)

	// And the Redis key that set lands under, scoped to this run.
	//
	// Readiness answers for whatever key set the service finds, and a cached set
	// outlives the run that fetched it: under the name the profile configures —
	// auth:jwks, in the test profile's own Redis database — sits whatever the
	// previous run published, with a TTL of three refresh intervals. A run that
	// starts against that reports ready a moment after app.New, before its own
	// fetch has landed; a request that beats the fetch misses on the kid the
	// stale set does not hold, is declined a refetch by the miss floor, and is
	// answered 401. A key this run owns cannot be pre-filled, so readiness here
	// means this run's set loaded — and a run that crashed or was interrupted
	// halfway cannot leave anything for the next one to race.
	//
	// Both variables are set for the process rather than restored at the end of
	// the test that happened to boot first: only config.Load reads either, and it
	// has read them by the time this returns.
	t.Setenv("JWKS_REDIS_KEY", smokeCacheKey)

	cfg, err := config.Load()
	if err != nil {
		keys.server.Close()
		return bootResult{err: fmt.Errorf("load config from the environment: %w", err)}
	}

	// app.New starts the results consumer and the reconciler on this context, so
	// it lives until the last test rather than until the end of one.
	ctx, cancel := context.WithCancel(context.Background())

	service, err := app.New(ctx, cfg)
	if err != nil {
		keys.server.Close()
		cancel()
		return bootResult{err: fmt.Errorf("app.New against the compose stack: %w", err)}
	}

	return bootResult{stack: &stack{
		router: service.Server,
		keys:   keys,
		// Ordered as the field says, and each step releases the one before it: the
		// context the service was booted on is cancelled, Close stops the three
		// loops and waits for them before it releases the pool and the clients
		// they query through, and only then does the endpoint the key refresher
		// fetches from go away.
		release: func() {
			cancel()
			service.Close()
			keys.server.Close()
		},
	}}
}

// readinessTimeout bounds the wait below. It is generous on purpose: what it
// waits for is one fetch of a few kilobytes plus one Redis write, and the
// deadline exists to fail a service that never gets there rather than to time a
// healthy one.
const readinessTimeout = 30 * time.Second

// readyPollEvery is how often the wait below asks.
const readyPollEvery = 250 * time.Millisecond

// waitReady blocks until the readiness route reports that the service can serve,
// and returns what it answered. It fails the test if readiness is never reached.
//
// The golden tier needs it before its first authenticated request, and the race
// it closes is not obvious: app.New starts the key set's initial sync on a
// goroutine and deliberately does not wait for it, so that a key endpoint that
// is a moment late leaves a service rejecting tokens rather than crash-looping.
// A request that arrives before that sync's RENAME finds no key for this run's
// kid — and the miss path does not save it, because the sync stamped lastAttempt
// on its way in and refreshIfDue declines everything inside the 30-second miss
// floor. The lookup then fails with errNoKeysCached, which the middleware answers
// as 503: nothing is known about the token, and a 401 would send a client with a
// good token off to re-authenticate against the dependency that is already
// broken. Readiness is the observable that is false until the key set is cached,
// so polling it is the wait — a sleep would be the same wait with a guess for a
// bound, and the guess is the flake.
func (s *stack) waitReady(t *testing.T) map[string]any {
	t.Helper()

	deadline := time.Now().Add(readinessTimeout)
	var last int
	var body map[string]any

	for time.Now().Before(deadline) {
		resp := s.probe(t, "/health")
		last = resp.StatusCode

		body = map[string]any{}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("GET /health answered with something that is not JSON: %v", err)
		}
		if last == fiber.StatusOK {
			return body
		}
		time.Sleep(readyPollEvery)
	}

	t.Fatalf("GET /health never became ready: %d, %v — the key set never loaded, or a dependency is down", last, body)
	return nil
}

// do sends a request through the real router.
func (s *stack) do(t *testing.T, req *http.Request) *http.Response {
	t.Helper()

	resp, err := s.router.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// smokeUser is the subject every token these tests mint carries. It is fixed so
// that the rows one test writes and another reads are attributed to the same
// account between runs, which is what lets the golden tier delete what it
// created rather than accumulating events in the shared database.
var smokeUser = uuid.MustParse("3f2b1a09-8c7d-4e6f-9a1b-2c3d4e5f6a7b")

// strangerUser is a second subject, and being a different one is the whole of
// its purpose: what an ordinary user may read is defined by not appearing in the
// photos, so the golden tier needs a caller who uploaded them and a caller who
// is in none of them. Same person for both, and every read assertion there
// proves nothing.
var strangerUser = uuid.MustParse("7c4e2b81-3d5a-4f6c-8b9e-0a1b2c3d4e5f")

// roleAdmin is the claim value auth-service mints for an administrator.
//
// The value is spelled out here while the payload's SHAPE is taken from
// middleware.Claims, and the split is deliberate: the struct is reused so a field
// this service reads but the stub forgets to set is a compile-visible difference
// rather than a passing test, and the string is not, because it is the wire
// contract between two services — importing it from the code under test would
// let a rename on both sides agree with itself and pass.
const roleAdmin = "admin"

// probe sends an unauthenticated GET, which is how a deployment calls the two
// routes that are not behind a token.
func (s *stack) probe(t *testing.T, path string) *http.Response {
	t.Helper()

	return s.do(t, httptest.NewRequest(http.MethodGet, path, nil))
}

// as returns a request carrying a token this service will verify, as an
// ordinary user: read-only, and shown only the events and photos they appear in.
//
// The least-privileged caller is the default deliberately. A test that needs an
// administrator has to say asAdmin, so one cannot reach a write route by not
// having thought about which of the two it holds — and the cases that prove a
// refusal are written the same way as the requests they are refusing.
func (s *stack) as(t *testing.T, method, path string, userID uuid.UUID, body string) *http.Request {
	t.Helper()

	return s.request(t, method, path, userID, "", body)
}

// asAdmin is the same request authenticated as an administrator: the only
// caller that may write, and the only one shown an event in full.
func (s *stack) asAdmin(t *testing.T, method, path string, userID uuid.UUID, body string) *http.Request {
	t.Helper()

	return s.request(t, method, path, userID, roleAdmin, body)
}

// request builds what both of the above send.
func (s *stack) request(t *testing.T, method, path string, userID uuid.UUID, role, body string) *http.Request {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	req := httptest.NewRequest(method, path, reader)
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	req.Header.Set(fiber.HeaderAuthorization, "Bearer "+s.keys.token(t, userID.String(), role))
	return req
}

// jwksStub is an auth-service stand-in: it publishes the public half of a key
// whose private half it keeps, so the service under test fetches its keys over
// HTTP and verifies tokens it did not mint.
//
// It is not closed by a test cleanup: the service fetches keys in the background
// for as long as it runs, so the endpoint has to outlive every test in the
// package rather than the one that happened to boot it — and the tier that ran
// second would be the one to report that it did not, as a readiness wait that
// never ends. stack.release closes it, after the service has stopped.
type jwksStub struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	kid    string
}

func newJWKSStub(t *testing.T) *jwksStub {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a signing key: %v", err)
	}

	// The kid is unique per stub, and it is the second line of defence rather
	// than the first.
	//
	// The first is the cache key, which this run owns (bootStack): a set nothing
	// else can have written holds this stub's key and no other. What the unique
	// kid forecloses is the shape of the alternative — a token whose kid some
	// other key set already publishes, because the service verifies against what
	// its cache holds and a background fetch is not something a request waits for.
	// It costs a string to make that impossible rather than unlikely.
	kid := "smoke-kid-" + uuid.NewString()
	document := testutil.JWKS(kid, &key.PublicKey)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", fiber.MIMEApplicationJSON)
		if err := json.NewEncoder(w).Encode(document); err != nil {
			// Logged, and deliberately not reported through t.
			//
			// This handler runs on the server's own goroutine, which can be
			// writing while no test is: the service fetches keys in the
			// background, so a fetch that the end of a run abandons — or one left
			// over from a test that already failed — fails here on a connection
			// that is gone. The testing package has no good answer for a log from
			// a goroutine that outlived its test: with a test still running it
			// records the failure against THAT test, which is how a broken write
			// in one tier has failed the other tier's reading of it, and with the
			// test finished it panics with "Log in goroutine after ... has
			// completed". A line here names the write instead, and the verdict
			// stays with what the write broke: the fetch, which the tier that
			// needed those keys reports as readiness that never arrived.
			log.Printf("jwks stub: write the key set: %v", err)
		}
	}))

	return &jwksStub{server: server, key: key, kid: kid}
}

// token mints an access token of the shape auth-service issues.
//
// It reuses middleware.Claims rather than restating the payload: a field this
// service reads that the stub did not set would otherwise be a difference
// between the two, and the test would pass on a token-shaped thing the real
// issuer never produces. Adding Role to that struct is what made this tier
// notice it had been minting tokens no account could hold — a token with no
// role is an ordinary user's, and every write here is an administrator's.
//
// role is the claim verbatim. It is deliberately not defaulted or normalised:
// passing the empty string mints the role-less token a refresh token or a
// pre-role deployment would produce, which is a case these tests need to be able
// to ask for.
func (s *jwksStub) token(t *testing.T, userID, role string) string {
	t.Helper()

	claims := middleware.Claims{
		UserID:    userID,
		Role:      role,
		TokenType: "access",
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = s.kid

	signed, err := token.SignedString(s.key)
	if err != nil {
		t.Fatalf("sign a token: %v", err)
	}
	return signed
}
