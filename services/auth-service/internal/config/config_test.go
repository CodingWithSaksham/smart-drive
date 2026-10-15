package config

import (
	"strings"
	"testing"
)

// These are the tests that need validate() itself, which is unexported and only
// reachable from Load(). They exist because the JWT pair is the one setting
// whose empty value is not a lax mode but a broken one, and that rule lives in
// validate() — see the comment there.

// minimalValidConfig sets exactly what validate() requires, so a case can
// change one field and know the refusal came from it.
func minimalValidConfig() *Config {
	return &Config{
		Database: DatabaseConfig{URL: "postgres://localhost/testdb"},
		JWT: JWTConfig{
			Issuer:   "auth-service",
			Audience: "smartdrive",
		},
		Email: EmailConfig{
			SMTPHost:     "smtp.test.com",
			SMTPUser:     "test@test.com",
			SMTPPassword: "testpass",
		},
		OAuth: OAuthConfig{
			GoogleClientID:     "test-id",
			GoogleClientSecret: "test-secret",
		},
	}
}

// TestValidateAcceptsTheConfiguredPair is the control: without it, a validate()
// that refused everything would pass the test below.
func TestValidateAcceptsTheConfiguredPair(t *testing.T) {
	t.Parallel()

	if err := minimalValidConfig().validate(); err != nil {
		t.Fatalf("validate() = %v, want the minimal valid config accepted", err)
	}
}

// TestValidateRefusesAnEmptyJWTSetting is the deploy-time half of an empty
// audience. A service configured with one mints every token with aud:[""], and
// the parser this same service validates with reads a single empty audience as
// a missing one — so login answers 200 and /v1/me and /v1/refresh answer 401
// for every token it has just issued. Nothing else in validate() catches it,
// and the process starts happily.
func TestValidateRefusesAnEmptyJWTSetting(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		empty func(*Config)
	}{
		{"JWT_AUDIENCE", func(c *Config) { c.JWT.Audience = "" }},
		{"JWT_ISSUER", func(c *Config) { c.JWT.Issuer = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := minimalValidConfig()
			tc.empty(cfg)

			err := cfg.validate()
			if err == nil {
				t.Fatalf("validate() accepted an empty %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Errorf("validate() error = %q, want it to name %s", err, tc.name)
			}
		})
	}
}
