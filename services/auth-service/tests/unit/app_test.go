package unit_test

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// stubEmailer is a stand-in for the one collaborator a test can supply without
// a server behind it. Nothing here sends mail; the constructor only has to see
// something that is not nil.
type stubEmailer struct{}

func (stubEmailer) SendOTPEmail(string, string) error { return nil }

// workingConfig is a config that gets app.New as far as its dependencies. The
// committed keypair loads, the JWT settings the constructor refuses empty are
// set, and the frontend URL keeps the CORS middleware from panicking on an
// empty origin, so the only thing left that can fail is the collaborator a case
// leaves nil.
func workingConfig() *config.Config {
	return &config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath: "../fixtures/rsa/private.pem",
			PublicKeyPath:  "../fixtures/rsa/public.pem",
			Issuer:         "test-issuer",
			Audience:       "test-audience",
		},
		// The CORS middleware panics on an empty origin list, which would make
		// every case fail on a zero Config for a reason that has nothing to do
		// with the guards — the same way the empty key paths would.
		App: config.AppConfig{FrontendURL: "http://localhost:5173"},
	}
}

// TestNewRefusesIncompleteDeps pins the contract Deps states. A nil dependency
// is a mistake at the call site, and without the check it is a mistake that
// surfaces later and elsewhere — the emailer's only shows up the first time
// somebody registers.
//
// The config is a working one on purpose, down to the committed keypair. With
// a zero Config this test passes whether or not the guards exist: NewJWTService
// runs and fails on the empty key paths, so every case below errors either way
// and the subtests assert nothing. A config that loads leaves the nil
// collaborator as the only thing that can produce the error, and the error is
// then read for the field it names rather than merely for being an error.
func TestNewRefusesIncompleteDeps(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })
	db := &gorm.DB{}

	for _, tc := range []struct {
		name    string
		deps    app.Deps
		wantErr string
	}{
		{"nothing at all", app.Deps{}, "Deps.DB is nil"},
		{"no database", app.Deps{Redis: redisClient, Emailer: stubEmailer{}}, "Deps.DB is nil"},
		{"no redis", app.Deps{DB: db, Emailer: stubEmailer{}}, "Deps.Redis is nil"},
		{"no emailer", app.Deps{DB: db, Redis: redisClient}, "Deps.Emailer is nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := app.New(workingConfig(), tc.deps)
			if err == nil {
				t.Fatal("New() assembled an app from an incomplete Deps")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New() error = %q, want it to name %s", err, tc.wantErr)
			}
		})
	}
}

// TestUnroutedRequestRendersTheServiceErrorShape pins that the app replaces
// Fiber's default error renderer. A request to a path the service does not
// serve is the cheapest way to reach it, and it is also the one every client
// meets: Fiber's own default answers "Cannot GET /nope" in plain text, while
// this service's contract is the {"error","message"} JSON envelope that every
// handler already speaks.
func TestUnroutedRequestRendersTheServiceErrorShape(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })

	fiberApp, err := app.New(workingConfig(), app.Deps{
		DB:      &gorm.DB{},
		Redis:   redisClient,
		Emailer: stubEmailer{},
	})
	if err != nil {
		t.Fatalf("assemble the app: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/no-such-route", nil)
	resp, err := fiberApp.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status: want 404, got %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Errorf("Content-Type = %q, want the JSON envelope", resp.Header.Get("Content-Type"))
	}

	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body.Error != "404" {
		t.Errorf("error = %q, want %q", body.Error, "404")
	}
	if body.Message != "Not Found" {
		t.Errorf("message = %q, want the error handler's own text", body.Message)
	}
}

// TestJWKSServesTheDiscoveryPathOnly pins the route table's half of key
// distribution: the document answers at the standard discovery path, and at no
// other. The convenience alias that used to answer beside it is gone — one
// document, one path — and a 200 on /jwks would be that alias coming back.
//
// Breaks if: the /.well-known/jwks.json route is dropped from app.New, or a
// second path to the same handler is registered again.
func TestJWKSServesTheDiscoveryPathOnly(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })

	fiberApp, err := app.New(workingConfig(), app.Deps{
		DB:      &gorm.DB{},
		Redis:   redisClient,
		Emailer: stubEmailer{},
	})
	if err != nil {
		t.Fatalf("assemble the app: %v", err)
	}

	get := func(path string) *http.Response {
		t.Helper()
		resp, err := fiberApp.Test(
			httptest.NewRequest(http.MethodGet, path, nil),
			fiber.TestConfig{Timeout: 5 * time.Second},
		)
		if err != nil {
			t.Fatalf("app.Test %s: %v", path, err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	// The document, not merely a 200: what a verifier selects a key from.
	resp := get("/.well-known/jwks.json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /.well-known/jwks.json: status %d, want 200", resp.StatusCode)
	}
	var doc service.JWKS
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		t.Fatalf("decode the published document: %v", err)
	}
	if len(doc.Keys) != 1 || doc.Keys[0].Kid == "" {
		t.Errorf("the published document is not the single signed key: %+v", doc.Keys)
	}

	if resp := get("/jwks"); resp.StatusCode != http.StatusNotFound {
		t.Errorf("GET /jwks: status %d, want 404 — the service serves the document on one path", resp.StatusCode)
	}
}

// TestNewReportsUnusableSigningKeys covers the other half of assembly: the
// collaborators are all present and the keys they sign with are not. keys/ is
// gitignored and absent in a fresh clone, so this is the failure a new
// deployment meets first, and it has to name the layer that failed — a service
// that assembled anyway would serve every route until the first login and then
// fail with nothing pointing at the key.
func TestNewReportsUnusableSigningKeys(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })

	cfg := workingConfig()
	cfg.JWT.PrivateKeyPath = "../fixtures/rsa/nonexistent.pem"

	svc, err := app.New(cfg, app.Deps{
		DB:      &gorm.DB{},
		Redis:   redisClient,
		Emailer: stubEmailer{},
	})
	if err == nil {
		t.Fatal("New() assembled an app that cannot sign a token")
	}
	if svc != nil {
		t.Error("New() returned an app alongside its error")
	}
	if !strings.Contains(err.Error(), "init JWT service") {
		t.Errorf("New() error = %q, want it to name the JWT service", err)
	}
}

// TestNewRefusesATypedNilEmailer covers the nil the guard above cannot see. Deps
// documents the check as catching a mistake at the call site before it surfaces
// far away, on the first /v1/register — and an interface value holding a typed
// nil is not == nil, so a `var e *service.EmailService` satisfies the comparison
// and reaches exactly that first register.
//
// The premise is asserted first, because the whole test is about the gap between
// the two checks: if the assignment below ever compared equal to nil, the case
// would be the plain-nil one and prove nothing about typed nils.
//
// Breaks if: the isNil guard is removed from the Emailer case, or the field goes
// back to a plain interface comparison.
func TestNewRefusesATypedNilEmailer(t *testing.T) {
	t.Parallel()

	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })

	// A *service.EmailService that was never constructed, stored in the
	// interface. Nothing in cmd/api produces one today; the guard's promise is
	// that a caller who does is told at assembly rather than at the first
	// register.
	var emailer *service.EmailService

	if service.EmailSender(emailer) == nil {
		t.Fatal("a typed-nil emailer compares equal to nil here, so this test exercises the plain nil the guard already catches")
	}

	fiberApp, err := app.New(workingConfig(), app.Deps{
		DB:      &gorm.DB{},
		Redis:   redisClient,
		Emailer: emailer,
	})
	if err == nil {
		t.Fatal("New() assembled an app whose emailer is a typed nil — the first register would panic into the recover middleware")
	}
	if fiberApp != nil {
		t.Error("New() returned an app alongside its error")
	}
	if !strings.Contains(err.Error(), "Deps.Emailer is nil") {
		t.Errorf("New() error = %q, want it to name Deps.Emailer", err)
	}
}

// TestARecoveredPanicLeavesARecord pins the one thing that makes an intermittent
// panic diagnosable: a record carrying the value that was raised and the stack it
// was raised on.
//
// The status is asserted alongside it because the record must not change what a
// caller sees. Fiber's default recover configuration records nothing at all —
// EnableStackTrace is false — so this test fails against the app as it was
// assembled, and the response is the only half that was ever observable: a 500
// whose message is the fixed one the error handler writes, and the access log's
// status line naming no line of code.
//
// Breaks if: recover.New() goes back to its default config, the
// StackTraceHandler stops rendering the panic value, or it stops rendering the
// stack (a value with no frames leaves an intermittent nil dereference
// undiagnosable — its value says what, and only the stack says where).
func TestARecoveredPanicLeavesARecord(t *testing.T) {
	// No t.Parallel: this swaps the process-wide logger.
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })

	fiberApp, err := app.New(workingConfig(), app.Deps{
		DB:      &gorm.DB{},
		Redis:   redisClient,
		Emailer: stubEmailer{},
	})
	if err != nil {
		t.Fatalf("assemble the app: %v", err)
	}

	// The value is unique to this test, so the assertion below cannot be
	// satisfied by a line some other test wrote into the same logger.
	const panicValue = "panic-record probe: auth-service panicked"

	// A route registered after app.New runs through the chain the constructor
	// installed — the recover middleware is first — so the panic below is the
	// one a handler raises in a deployment.
	fiberApp.Get("/panic-probe", func(fiber.Ctx) error { panic(panicValue) })

	resp, err := fiberApp.Test(
		httptest.NewRequest(http.MethodGet, "/panic-probe", nil),
		fiber.TestConfig{Timeout: 5 * time.Second},
	)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 — a recovered panic is still a 500", resp.StatusCode)
	}

	record := logged.String()
	if !strings.Contains(record, panicValue) {
		t.Errorf("the panic's value is nowhere in the log: %q", record)
	}
	// The test's own frame, by name: the value alone says what was raised and
	// nothing about where.
	if !strings.Contains(record, "TestARecoveredPanicLeavesARecord") {
		t.Errorf("the record carries no stack naming the code that panicked: %q", record)
	}
}
