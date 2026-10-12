package config

import (
	"fmt"
	"net/url"
	"os"
	"time"
)

type Config struct {
	Port                string
	Environment         string
	ServiceName         string
	DatabaseURL         string
	RedisURL            string
	RedisKey            string
	JWKSURL             string
	JWKSRefreshInterval time.Duration
	FrontendURL         string
}

/*
Load configuration from environment variables

Returns:

	*Config: Loaded configuration
	error: Configuration validation error if required vars missing or invalid
*/
func Load() (*Config, error) {
	refreshInterval, err := time.ParseDuration(getEnv("JWKS_REFRESH_INTERVAL", "15m"))
	if err != nil {
		return nil, fmt.Errorf("invalid JWKS_REFRESH_INTERVAL: %w", err)
	}

	cfg := &Config{
		Port:                getEnv("PORT", "8084"),
		Environment:         getEnv("ENVIRONMENT", "development"),
		ServiceName:         getEnv("SERVICE_NAME", "event-service"),
		DatabaseURL:         getEnv("DATABASE_URL", ""),
		RedisURL:            getEnv("REDIS_URL", "redis://localhost:6379"),
		RedisKey:            getEnv("JWKS_REDIS_KEY", "auth:jwks"),
		JWKSURL:             getEnv("JWKS_URL", ""),
		JWKSRefreshInterval: refreshInterval,
		FrontendURL:         getEnv("FRONTEND_URL", "http://localhost:5173"),
	}

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func (c *Config) validate() error {
	if c.DatabaseURL == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	if c.JWKSURL == "" {
		return fmt.Errorf("JWKS_URL is required")
	}

	jwksURL, err := url.Parse(c.JWKSURL)
	if err != nil {
		return fmt.Errorf("invalid JWKS_URL: %w", err)
	}
	if jwksURL.Scheme != "http" && jwksURL.Scheme != "https" {
		return fmt.Errorf("invalid JWKS_URL: scheme must be http or https")
	}
	if jwksURL.Host == "" {
		return fmt.Errorf("invalid JWKS_URL: missing host")
	}

	if c.JWKSRefreshInterval <= 0 {
		return fmt.Errorf("invalid JWKS_REFRESH_INTERVAL: must be positive")
	}

	return nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}
