package unit_test

import (
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
)

// requiredEnvVars are the variables config.Load() refuses to start without.
var requiredEnvVars = []string{
	"DATABASE_URL",
	"SMTP_HOST",
	"SMTP_USER",
	"SMTP_PASSWORD",
	"GOOGLE_CLIENT_ID",
	"GOOGLE_CLIENT_SECRET",
}

// defaultedEnvVars are read with a fallback, so blanking them exercises the
// documented default rather than whatever the developer's shell happens to set.
var defaultedEnvVars = []string{
	"PORT",
	"ENV",
	"ACCESS_TOKEN_EXPIRY",
	"REFRESH_TOKEN_EXPIRY",
}

// These tests are deliberately NOT parallel. They mutate process-wide
// environment variables, and t.Setenv panics when a test is parallel. They
// previously used os.Setenv/os.Unsetenv/os.Clearenv from parallel tests, so
// they raced with every other test in the package: a Clearenv() landing between
// another test's Setenv and its config.Load() produced spurious "DATABASE_URL is
// required" failures. t.Setenv restores each variable automatically and scopes
// the change to the test that made it.

func TestLoad(t *testing.T) {
	t.Run("loads with valid config", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://localhost/testdb")
		t.Setenv("SMTP_HOST", "smtp.test.com")
		t.Setenv("SMTP_USER", "test@test.com")
		t.Setenv("SMTP_PASSWORD", "testpass")
		t.Setenv("GOOGLE_CLIENT_ID", "test-client-id")
		t.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Database.URL != "postgres://localhost/testdb" {
			t.Errorf("Database.URL = %v, want postgres://localhost/testdb", cfg.Database.URL)
		}
	})

	t.Run("fails without required config", func(t *testing.T) {
		// Blank each required var individually rather than calling
		// os.Clearenv(), which would wipe the entire process environment.
		for _, key := range requiredEnvVars {
			t.Setenv(key, "")
		}

		if _, err := config.Load(); err == nil {
			t.Error("Load() should fail without required config")
		}
	})
}

func TestConfigDefaults(t *testing.T) {
	for _, key := range defaultedEnvVars {
		t.Setenv(key, "")
	}

	t.Setenv("DATABASE_URL", "postgres://localhost/testdb")
	t.Setenv("SMTP_HOST", "smtp.test.com")
	t.Setenv("SMTP_USER", "test@test.com")
	t.Setenv("SMTP_PASSWORD", "testpass")
	t.Setenv("GOOGLE_CLIENT_ID", "test-id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	// Check defaults
	if cfg.Server.Port != "3000" {
		t.Errorf("Server.Port = %v, want 3000", cfg.Server.Port)
	}
	if cfg.Server.Env != "development" {
		t.Errorf("Server.Env = %v, want development", cfg.Server.Env)
	}
	if cfg.JWT.AccessTokenExpiry != 15*time.Minute {
		t.Errorf("JWT.AccessTokenExpiry = %v, want 15m", cfg.JWT.AccessTokenExpiry)
	}
	if cfg.JWT.RefreshTokenExpiry != 168*time.Hour {
		t.Errorf("JWT.RefreshTokenExpiry = %v, want 168h", cfg.JWT.RefreshTokenExpiry)
	}
}
