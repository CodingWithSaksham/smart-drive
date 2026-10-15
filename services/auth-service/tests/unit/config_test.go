package unit_test

import (
	"bytes"
	"log"
	"os"
	"strings"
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
//
// JWT_ISSUER and JWT_AUDIENCE are in this set rather than requiredEnvVars on
// purpose: an existing environment that sets neither must keep starting, which
// is what makes the tightening of the validator a deploy-time change and not a
// configuration one.
var defaultedEnvVars = []string{
	"PORT",
	"ENV",
	"ACCESS_TOKEN_EXPIRY",
	"REFRESH_TOKEN_EXPIRY",
	"JWT_ISSUER",
	"JWT_AUDIENCE",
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

	// The values every consumer pins. They are a cross-service contract, so the
	// default is asserted here rather than left to whichever environment happens
	// to set them.
	if cfg.JWT.Issuer != "auth-service" {
		t.Errorf("JWT.Issuer = %q, want auth-service", cfg.JWT.Issuer)
	}
	if cfg.JWT.Audience != "smartdrive" {
		t.Errorf("JWT.Audience = %q, want smartdrive", cfg.JWT.Audience)
	}
}

// TestJWTSettingsAreRead pins that the two values are read from the
// environment rather than fixed at the default.
func TestJWTSettingsAreRead(t *testing.T) {
	t.Setenv("JWT_ISSUER", "someone-else")
	t.Setenv("JWT_AUDIENCE", "somewhere-else")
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

	if cfg.JWT.Issuer != "someone-else" {
		t.Errorf("JWT.Issuer = %q, want someone-else", cfg.JWT.Issuer)
	}
	if cfg.JWT.Audience != "somewhere-else" {
		t.Errorf("JWT.Audience = %q, want somewhere-else", cfg.JWT.Audience)
	}
}

// TestTrustedProxies covers the setting the limiter's per-client keying rests
// on. It is a comma-separated list of the addresses whose X-Forwarded-For the
// service believes.
//
// The empty case is the one that matters most: an environment that upgrades
// without setting the variable must keep the old behaviour — every caller
// behind the proxy sharing one bucket — rather than gaining a trust list it
// never asked for. The last case refuses a malformed entry at startup, because
// a trust list that silently ignores what it cannot parse is a list an
// operator believes is doing something it is not.
func TestTrustedProxies(t *testing.T) {
	validEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("TRUSTED_PROXIES", "")
		t.Setenv("DATABASE_URL", "postgres://localhost/testdb")
		t.Setenv("SMTP_HOST", "smtp.test.com")
		t.Setenv("SMTP_USER", "test@test.com")
		t.Setenv("SMTP_PASSWORD", "testpass")
		t.Setenv("GOOGLE_CLIENT_ID", "test-id")
		t.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")
	}

	t.Run("unset trusts nothing", func(t *testing.T) {
		validEnv(t)

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if len(cfg.Server.TrustedProxies) != 0 {
			t.Errorf("Server.TrustedProxies = %v, want empty", cfg.Server.TrustedProxies)
		}
	})

	t.Run("a malformed entry is refused", func(t *testing.T) {
		validEnv(t)
		t.Setenv("TRUSTED_PROXIES", "172.20.0.2,not-an-address")

		if _, err := config.Load(); err == nil {
			t.Fatal("Load() accepted a TRUSTED_PROXIES entry that is not an IP or CIDR")
		}
	})

	// An address written in any but its reduced form is a trust list that is
	// silently empty: the server stores the entry as written and looks it up
	// canonically, so the two never meet and the proxy is never trusted. It is
	// a refusal rather than a warning precisely because the symptom is silence.
	t.Run("an address that can never match is refused", func(t *testing.T) {
		validEnv(t)
		t.Setenv("TRUSTED_PROXIES", "2001:DB8::1")

		_, err := config.Load()
		if err == nil {
			t.Fatal("Load() accepted an IPv6 address in a form the server's lookup can never produce")
		}
		if !strings.Contains(err.Error(), "2001:db8::1") {
			t.Errorf("Load() error = %q, want it to name the form that matches", err)
		}
	})

	// A range is legal, and it is the shape that goes wrong: the Docker bridge
	// gateway sits inside the compose subnet and reaches this service without
	// passing the proxy. It is announced rather than refused, so a deployment
	// that writes one has said so out loud.
	t.Run("a range is warned about", func(t *testing.T) {
		validEnv(t)
		t.Setenv("TRUSTED_PROXIES", "172.20.0.0/16")

		var logged bytes.Buffer
		log.SetOutput(&logged)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })

		if _, err := config.Load(); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if !strings.Contains(logged.String(), "172.20.0.0/16") {
			t.Errorf("startup said nothing about the range, logged %q", logged.String())
		}
	})

	t.Run("a single address in CIDR form is not warned about", func(t *testing.T) {
		validEnv(t)
		t.Setenv("TRUSTED_PROXIES", "172.20.0.2/32")

		var logged bytes.Buffer
		log.SetOutput(&logged)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })

		if _, err := config.Load(); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		if logged.Len() != 0 {
			t.Errorf("a /32 is one address, but startup warned about it: %q", logged.String())
		}
	})

	t.Run("a list is split and trimmed", func(t *testing.T) {
		validEnv(t)
		t.Setenv("TRUSTED_PROXIES", " 172.20.0.2 , 10.1.2.0/24 ,")

		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}

		want := []string{"172.20.0.2", "10.1.2.0/24"}
		if len(cfg.Server.TrustedProxies) != len(want) {
			t.Fatalf("Server.TrustedProxies = %v, want %v", cfg.Server.TrustedProxies, want)
		}
		for i, entry := range want {
			if cfg.Server.TrustedProxies[i] != entry {
				t.Errorf("Server.TrustedProxies[%d] = %q, want %q", i, cfg.Server.TrustedProxies[i], entry)
			}
		}
	})
}

// validLoadEnv sets every variable config.Load() requires, so a case can blank
// or malform exactly one of them and know the refusal came from it.
func validLoadEnv(t *testing.T) {
	t.Helper()
	t.Setenv("DATABASE_URL", "postgres://localhost/testdb")
	t.Setenv("SMTP_HOST", "smtp.test.com")
	t.Setenv("SMTP_USER", "test@test.com")
	t.Setenv("SMTP_PASSWORD", "testpass")
	t.Setenv("GOOGLE_CLIENT_ID", "test-id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")
}

// TestLoadRefusesEachRequiredVariableSeparately is the per-variable half of
// TestLoad's aggregate check. That test blanks all six required variables at
// once, so every one of the six guards in validate() satisfies it — the first
// one to run is the only one ever executed, and deleting any of the other five
// would leave it green. Each case here blanks exactly one variable and reads
// the error for the name it must carry, so the variable removed is the only
// thing that can have produced the refusal.
func TestLoadRefusesEachRequiredVariableSeparately(t *testing.T) {
	for _, missing := range requiredEnvVars {
		t.Run("without "+missing, func(t *testing.T) {
			validLoadEnv(t)
			t.Setenv(missing, "")

			_, err := config.Load()
			if err == nil {
				t.Fatalf("Load() started with %s unset", missing)
			}
			if !strings.Contains(err.Error(), missing) {
				t.Errorf("Load() error = %q, want it to name %s", err, missing)
			}
		})
	}
}

// TestLoadRefusesMalformedValues covers the three settings that are parsed
// rather than merely read. Each gets its own case because they fail in the same
// place and for the same reason — a typo — and a run that stops at the first
// one would leave the other two unread.
func TestLoadRefusesMalformedValues(t *testing.T) {
	for _, tc := range []struct{ name, key, value string }{
		{"ACCESS_TOKEN_EXPIRY", "ACCESS_TOKEN_EXPIRY", "fifteen-minutes"},
		{"REFRESH_TOKEN_EXPIRY", "REFRESH_TOKEN_EXPIRY", "one week"},
		{"SMTP_PORT", "SMTP_PORT", "five-eighty-seven"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			validLoadEnv(t)
			t.Setenv(tc.key, tc.value)

			_, err := config.Load()
			if err == nil {
				t.Fatalf("Load() started with %s=%q", tc.key, tc.value)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("Load() error = %q, want it to name %s", err, tc.key)
			}
		})
	}
}
