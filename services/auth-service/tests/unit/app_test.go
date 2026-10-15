package unit_test

import (
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/redis/go-redis/v9"
	"gorm.io/gorm"
)

// stubEmailer is a stand-in for the one collaborator a test can supply without
// a server behind it. Nothing here sends mail; the constructor only has to see
// something that is not nil.
type stubEmailer struct{}

func (stubEmailer) SendOTPEmail(string, string) error { return nil }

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

	workingConfig := &config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath: "../fixtures/rsa/private.pem",
			PublicKeyPath:  "../fixtures/rsa/public.pem",
		},
		// The CORS middleware panics on an empty origin list, which would make
		// every case below fail on a zero Config for a reason that has nothing
		// to do with the guards — the same way the empty key paths would.
		App: config.AppConfig{FrontendURL: "http://localhost:5173"},
	}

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
			_, err := app.New(workingConfig, tc.deps)
			if err == nil {
				t.Fatal("New() assembled an app from an incomplete Deps")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("New() error = %q, want it to name %s", err, tc.wantErr)
			}
		})
	}
}
