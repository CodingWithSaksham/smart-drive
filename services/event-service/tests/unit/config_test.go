package unit_test

import (
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
)

// envVars lists every variable Load reads. Each subtest blanks them all before
// applying its own values, so whatever the developer's shell exports cannot
// leak into an assertion.
var envVars = []string{
	"PORT",
	"ENVIRONMENT",
	"SERVICE_NAME",
	"DATABASE_URL",
	"REDIS_URL",
	"JWKS_REDIS_KEY",
	"JWKS_URL",
	"JWKS_REFRESH_INTERVAL",
	"FRONTEND_URL",
}

// requiredEnv are the variables Load fails closed without.
var requiredEnv = map[string]string{
	"DATABASE_URL": "postgres://smartdrive:smartdrive@postgres:5432/smartdrive?sslmode=disable",
	"JWKS_URL":     "http://auth-service:8081/jwks",
}

// setEnv blanks every variable Load reads, then applies overrides; a "" value
// counts as unset.
//
// These tests are deliberately NOT parallel: t.Setenv mutates process-wide
// environment variables and panics in a parallel test, so do not add
// t.Parallel() here or to any subtest.
func setEnv(t *testing.T, overrides map[string]string) {
	t.Helper()

	for _, key := range envVars {
		t.Setenv(key, "")
	}
	for key, value := range overrides {
		t.Setenv(key, value)
	}
}

func TestLoadDefaults(t *testing.T) {
	setEnv(t, requiredEnv)

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"Port", cfg.Port, "8084"},
		{"Environment", cfg.Environment, "development"},
		{"ServiceName", cfg.ServiceName, "event-service"},
		{"DatabaseURL", cfg.DatabaseURL, requiredEnv["DATABASE_URL"]},
		{"RedisURL", cfg.RedisURL, "redis://localhost:6379"},
		{"RedisKey", cfg.RedisKey, "auth:jwks"},
		{"JWKSURL", cfg.JWKSURL, requiredEnv["JWKS_URL"]},
		{"JWKSRefreshInterval", cfg.JWKSRefreshInterval, 15 * time.Minute},
		{"FrontendURL", cfg.FrontendURL, "http://localhost:5173"},
	}

	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
}

func TestLoadOverrides(t *testing.T) {
	setEnv(t, map[string]string{
		"PORT":                  "9999",
		"ENVIRONMENT":           "production",
		"SERVICE_NAME":          "events",
		"DATABASE_URL":          "postgres://user:pass@db:5432/other?sslmode=require",
		"REDIS_URL":             "redis://cache:6379",
		"JWKS_REDIS_KEY":        "custom:jwks",
		"JWKS_URL":              "https://auth.smartdrive.app/.well-known/jwks.json",
		"JWKS_REFRESH_INTERVAL": "90s",
		"FRONTEND_URL":          "https://smartdrive.app",
	})

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	checks := []struct {
		name string
		got  any
		want any
	}{
		{"Port", cfg.Port, "9999"},
		{"Environment", cfg.Environment, "production"},
		{"ServiceName", cfg.ServiceName, "events"},
		{"DatabaseURL", cfg.DatabaseURL, "postgres://user:pass@db:5432/other?sslmode=require"},
		{"RedisURL", cfg.RedisURL, "redis://cache:6379"},
		{"RedisKey", cfg.RedisKey, "custom:jwks"},
		{"JWKSURL", cfg.JWKSURL, "https://auth.smartdrive.app/.well-known/jwks.json"},
		{"JWKSRefreshInterval", cfg.JWKSRefreshInterval, 90 * time.Second},
		{"FrontendURL", cfg.FrontendURL, "https://smartdrive.app"},
	}

	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		wantErr   string
	}{
		{
			name:      "missing DATABASE_URL",
			overrides: map[string]string{"DATABASE_URL": ""},
			wantErr:   "DATABASE_URL",
		},
		{
			name:      "missing JWKS_URL",
			overrides: map[string]string{"JWKS_URL": ""},
			wantErr:   "JWKS_URL",
		},
		{
			name:      "JWKS_URL without scheme",
			overrides: map[string]string{"JWKS_URL": "auth-service:8081/jwks"},
			wantErr:   "JWKS_URL",
		},
		{
			name:      "JWKS_URL with non-http scheme",
			overrides: map[string]string{"JWKS_URL": "ftp://x/y"},
			wantErr:   "JWKS_URL",
		},
		{
			name:      "JWKS_REFRESH_INTERVAL not a duration",
			overrides: map[string]string{"JWKS_REFRESH_INTERVAL": "soon"},
			wantErr:   "JWKS_REFRESH_INTERVAL",
		},
		{
			name:      "JWKS_REFRESH_INTERVAL zero",
			overrides: map[string]string{"JWKS_REFRESH_INTERVAL": "0s"},
			wantErr:   "JWKS_REFRESH_INTERVAL",
		},
		{
			name:      "JWKS_REFRESH_INTERVAL negative",
			overrides: map[string]string{"JWKS_REFRESH_INTERVAL": "-5m"},
			wantErr:   "JWKS_REFRESH_INTERVAL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := make(map[string]string, len(requiredEnv)+len(tt.overrides))
			for key, value := range requiredEnv {
				env[key] = value
			}
			for key, value := range tt.overrides {
				env[key] = value
			}
			setEnv(t, env)

			_, err := config.Load()
			if err == nil {
				t.Fatalf("Load() error = nil, want error mentioning %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Load() error = %q, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}
