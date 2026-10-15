package unit_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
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
// committed keypair loads, and the frontend URL keeps the CORS middleware from
// panicking on an empty origin, so the only thing left that can fail is the
// collaborator a case leaves nil.
func workingConfig() *config.Config {
	return &config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath: "../fixtures/rsa/private.pem",
			PublicKeyPath:  "../fixtures/rsa/public.pem",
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
