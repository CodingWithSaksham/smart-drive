package unit_test

import (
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
// somebody registers. New already refuses a keypair it cannot load; this is the
// same refusal for the collaborators that have no constructor to fail in.
func TestNewRefusesIncompleteDeps(t *testing.T) {
	redisClient := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0"})
	t.Cleanup(func() { _ = redisClient.Close() })
	db := &gorm.DB{}

	for _, tc := range []struct {
		name string
		deps app.Deps
	}{
		{"nothing at all", app.Deps{}},
		{"no database", app.Deps{Redis: redisClient, Emailer: stubEmailer{}}},
		{"no redis", app.Deps{DB: db, Emailer: stubEmailer{}}},
		{"no emailer", app.Deps{DB: db, Redis: redisClient}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := app.New(&config.Config{}, tc.deps); err == nil {
				t.Fatal("New() assembled an app from an incomplete Deps")
			}
		})
	}
}
