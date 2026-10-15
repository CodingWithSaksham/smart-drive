package config

import (
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type Config struct {
	Server   ServerConfig
	Database DatabaseConfig
	Redis    RedisConfig
	JWT      JWTConfig
	Email    EmailConfig
	OAuth    OAuthConfig
	App      AppConfig
}

type ServerConfig struct {
	Port string
	Env  string
	// TrustedProxies are the addresses whose X-Forwarded-For this service
	// believes when it works out which client a request came from: the proxy
	// or proxies in front of it, named individually rather than by the network
	// they sit on. Empty — the default — believes nobody, which leaves every
	// caller sharing the one bucket the proxy's own address gives them. That is
	// degraded rather than unsafe, and it is what an environment gets if it
	// upgrades without setting the variable.
	TrustedProxies []string
}

type DatabaseConfig struct {
	URL string
}

type RedisConfig struct {
	URL string
}

type JWTConfig struct {
	PrivateKeyPath     string
	PublicKeyPath      string
	AccessTokenExpiry  time.Duration
	RefreshTokenExpiry time.Duration
	// Issuer and Audience are minted into every token and required of every
	// token this service accepts. Both are optional: they default to the values
	// consumers pin, so an environment that sets neither keeps working.
	Issuer   string
	Audience string
}

type EmailConfig struct {
	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPassword string
	FromEmail    string
}

type OAuthConfig struct {
	GoogleClientID     string
	GoogleClientSecret string
	GoogleRedirectURL  string
}

type AppConfig struct {
	AppURL      string
	FrontendURL string
}

/*
Load configuration from environment variables

Returns:

	*Config: Loaded configuration
	error: Configuration validation error if required vars missing
*/
func Load() (*Config, error) {
	godotenv.Load()

	accessTokenExpiry, err := time.ParseDuration(getEnv("ACCESS_TOKEN_EXPIRY", "15m"))
	if err != nil {
		return nil, fmt.Errorf("invalid ACCESS_TOKEN_EXPIRY: %w", err)
	}

	refreshTokenExpiry, err := time.ParseDuration(getEnv("REFRESH_TOKEN_EXPIRY", "168h"))
	if err != nil {
		return nil, fmt.Errorf("invalid REFRESH_TOKEN_EXPIRY: %w", err)
	}

	smtpPort, err := strconv.Atoi(getEnv("SMTP_PORT", "587"))
	if err != nil {
		return nil, fmt.Errorf("invalid SMTP_PORT: %w", err)
	}

	cfg := &Config{
		Server: ServerConfig{
			Port:           getEnv("PORT", "3000"),
			Env:            getEnv("ENV", "development"),
			TrustedProxies: splitList(getEnv("TRUSTED_PROXIES", "")),
		},
		Database: DatabaseConfig{
			URL: getEnv("DATABASE_URL", ""),
		},
		Redis: RedisConfig{
			URL: getEnv("REDIS_URL", "redis://localhost:6379"),
		},
		JWT: JWTConfig{
			PrivateKeyPath:     getEnv("JWT_PRIVATE_KEY_PATH", "./keys/private.pem"),
			PublicKeyPath:      getEnv("JWT_PUBLIC_KEY_PATH", "./keys/public.pem"),
			AccessTokenExpiry:  accessTokenExpiry,
			RefreshTokenExpiry: refreshTokenExpiry,
			Issuer:             getEnv("JWT_ISSUER", "auth-service"),
			Audience:           getEnv("JWT_AUDIENCE", "smartdrive"),
		},
		Email: EmailConfig{
			SMTPHost:     getEnv("SMTP_HOST", ""),
			SMTPPort:     smtpPort,
			SMTPUser:     getEnv("SMTP_USER", ""),
			SMTPPassword: getEnv("SMTP_PASSWORD", ""),
			FromEmail:    getEnv("FROM_EMAIL", ""),
		},
		OAuth: OAuthConfig{
			GoogleClientID:     getEnv("GOOGLE_CLIENT_ID", ""),
			GoogleClientSecret: getEnv("GOOGLE_CLIENT_SECRET", ""),
			GoogleRedirectURL:  getEnv("GOOGLE_REDIRECT_URL", ""),
		},
		App: AppConfig{
			AppURL:      getEnv("APP_URL", "http://localhost:3000"),
			FrontendURL: getEnv("FRONTEND_URL", "http://localhost:5173"),
		},
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func (c *Config) validate() error {
	if c.Database.URL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	if c.Email.SMTPHost == "" {
		return fmt.Errorf("SMTP_HOST is required")
	}
	if c.Email.SMTPUser == "" {
		return fmt.Errorf("SMTP_USER is required")
	}
	if c.Email.SMTPPassword == "" {
		return fmt.Errorf("SMTP_PASSWORD is required")
	}
	if c.OAuth.GoogleClientID == "" {
		return fmt.Errorf("GOOGLE_CLIENT_ID is required")
	}
	if c.OAuth.GoogleClientSecret == "" {
		return fmt.Errorf("GOOGLE_CLIENT_SECRET is required")
	}

	// An empty issuer and an empty audience are both unusable, and they are not
	// unusable in the same way — which is why both are refused here rather than
	// left to the validator, where only one of them fails loudly.
	//
	// jwt.WithIssuer("") compares an expected issuer of "" against the token's,
	// so a service configured that way stops requiring one at all: it is a lax
	// mode, and it is the operator's to choose. jwt.WithAudience("") disables
	// nothing. v5 treats a single empty audience as a missing one
	// (verifyAudience), so a service configured with an empty audience mints
	// every token carrying aud:[""] and then refuses all of them itself: login
	// answers 200 while /v1/me and /v1/refresh answer 401, for tokens this very
	// process signed. That is a silent breakage rather than a relaxed check,
	// and it is why the value has to be non-empty.
	if c.JWT.Issuer == "" {
		return fmt.Errorf("JWT_ISSUER must not be empty")
	}
	if c.JWT.Audience == "" {
		return fmt.Errorf("JWT_AUDIENCE must not be empty")
	}

	// A trust list is the one setting here whose mistakes are silent. An entry
	// that is not an address is dropped by the server's own parser with no more
	// than a log line, and the deployment then runs with a trust list shorter
	// than the operator wrote — believing its limiter keys per client while it
	// keys on the proxy.
	for _, proxy := range c.Server.TrustedProxies {
		if ip := net.ParseIP(proxy); ip != nil {
			// The server keys its lookup on the canonical string but stores the
			// entry as written, so an unreduced address is filed under a key
			// its own lookup cannot produce: 2001:DB8::1 is never matched by
			// the 2001:db8::1 it is looked up as. That is a trust list which is
			// silently empty — the failure this whole setting exists to make
			// loud — so it is refused rather than logged.
			if canonical := ip.String(); canonical != proxy {
				return fmt.Errorf("invalid TRUSTED_PROXIES entry %q: write it as %q, which is the form the address is matched in", proxy, canonical)
			}
			continue
		}

		_, network, err := net.ParseCIDR(proxy)
		if err != nil {
			return fmt.Errorf("invalid TRUSTED_PROXIES entry %q: not an IP address or CIDR range", proxy)
		}

		// A range is legal and is the shape that goes wrong, so it is allowed
		// and announced. The compose subnet contains the Docker bridge gateway,
		// and a caller on the host reaches this service from that gateway —
		// meaning a range wide enough to cover the proxy's neighbours covers
		// the one caller that went around the proxy, and that caller writes its
		// own X-Forwarded-For. A single address in CIDR form says no such
		// thing, so it is not worth a line.
		if ones, bits := network.Mask.Size(); ones != bits {
			log.Printf("TRUSTED_PROXIES: %q is a range. Every address in it is trusted to set X-Forwarded-For, including any — the Docker bridge gateway, for one — that reaches this service without passing the proxy; name the proxy's own address instead.", proxy)
		}
	}

	return nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

// splitList reads a comma-separated setting into its entries, dropping the
// blanks so a trailing comma or the space after one is not an entry of its own.
func splitList(raw string) []string {
	var entries []string
	for _, entry := range strings.Split(raw, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			entries = append(entries, entry)
		}
	}
	return entries
}
