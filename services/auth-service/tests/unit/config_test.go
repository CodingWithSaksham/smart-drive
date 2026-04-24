package unit_test

import (
	"os"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
)

func TestLoad(t *testing.T) {
	t.Parallel()
	t.Run("loads with valid config", func(t *testing.T) {
		// Set required env vars
		os.Setenv("DATABASE_URL", "postgres://localhost/testdb")
		os.Setenv("SMTP_HOST", "smtp.test.com")
		os.Setenv("SMTP_USER", "test@test.com")
		os.Setenv("SMTP_PASSWORD", "testpass")
		os.Setenv("GOOGLE_CLIENT_ID", "test-client-id")
		os.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")

		defer func() {
			os.Unsetenv("DATABASE_URL")
			os.Unsetenv("SMTP_HOST")
			os.Unsetenv("SMTP_USER")
			os.Unsetenv("SMTP_PASSWORD")
			os.Unsetenv("GOOGLE_CLIENT_ID")
			os.Unsetenv("GOOGLE_CLIENT_SECRET")
		}()

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		if cfg.Database.URL != "postgres://localhost/testdb" {
			t.Errorf("Database.URL = %v, want postgres://localhost/testdb", cfg.Database.URL)
		}
	})

	t.Run("fails without required config", func(t *testing.T) {
		os.Clearenv()
		_, err := config.Load()
		if err == nil {
			t.Error("Load() should fail without required config")
		}
	})
}

func TestConfigDefaults(t *testing.T) {
	t.Parallel()

	os.Setenv("DATABASE_URL", "postgres://localhost/testdb")
	os.Setenv("SMTP_HOST", "smtp.test.com")
	os.Setenv("SMTP_USER", "test@test.com")
	os.Setenv("SMTP_PASSWORD", "testpass")
	os.Setenv("GOOGLE_CLIENT_ID", "test-id")
	os.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")

	defer func() {
		os.Unsetenv("DATABASE_URL")
		os.Unsetenv("SMTP_HOST")
		os.Unsetenv("SMTP_USER")
		os.Unsetenv("SMTP_PASSWORD")
		os.Unsetenv("GOOGLE_CLIENT_ID")
		os.Unsetenv("GOOGLE_CLIENT_SECRET")
	}()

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
