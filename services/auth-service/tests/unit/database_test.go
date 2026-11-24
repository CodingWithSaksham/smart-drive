package unit_test

import (
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
)

// neitherPort has nothing listening on it, so a connect attempt is refused at
// once rather than waiting out a network timeout.
const neitherPort = "127.0.0.1:1"

// TestNewPostgresDBReportsAnUnreachableServer pins that a connection failure is
// reported as one. Both stores are opened before the service listens, so this
// is the error a deployment sees on a bad DATABASE_URL, and it has to name the
// thing that failed rather than a nil pointer somewhere further along.
func TestNewPostgresDBReportsAnUnreachableServer(t *testing.T) {
	t.Parallel()

	db, err := database.NewPostgresDB("postgres://user:pw@" + neitherPort + "/smartdrive?sslmode=disable")
	if err == nil {
		t.Fatal("NewPostgresDB() connected to a port with nothing on it")
	}
	if db != nil {
		t.Error("NewPostgresDB() returned a *gorm.DB alongside its error")
	}
	if !strings.Contains(err.Error(), "failed to connect to database") {
		t.Errorf("NewPostgresDB() error = %q, want it to name the connection failure", err)
	}
}

// TestNewRedisClientRefusesWhatItCannotUse covers the two ways the Redis
// client is rejected at startup: a URL that does not parse, and a server that
// does not answer. The second is the one an operator meets in practice, and it
// must be a startup failure — the rate limiter and the OAuth exchange store both fail
// closed, but not until they are already serving traffic.
func TestNewRedisClientRefusesWhatItCannotUse(t *testing.T) {
	t.Parallel()

	t.Run("a URL that is not a URL", func(t *testing.T) {
		t.Parallel()

		client, err := database.NewRedisClient("not a redis url")
		if err == nil {
			t.Fatal("NewRedisClient() accepted a string that is not a URL")
		}
		if client != nil {
			t.Error("NewRedisClient() returned a client alongside its error")
		}
		if !strings.Contains(err.Error(), "failed to parse redis URL") {
			t.Errorf("NewRedisClient() error = %q, want it to name the URL parse", err)
		}
	})

	t.Run("a server that never answers", func(t *testing.T) {
		t.Parallel()

		client, err := database.NewRedisClient("redis://" + neitherPort)
		if err == nil {
			t.Fatal("NewRedisClient() accepted a server with nothing listening")
		}
		if client != nil {
			t.Error("NewRedisClient() returned a client alongside its error")
		}
		if !strings.Contains(err.Error(), "failed to ping redis") {
			t.Errorf("NewRedisClient() error = %q, want it to name the ping", err)
		}
	})
}
