package config

import "os"

type Config struct {
	Port        string
	DatabaseURL string
	JWKSURL     string
	RedisURL    string
	RedisKey    string
}

func Load() Config {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8084"
	}

	// TODO: Remove this temporary fetch URL in production and configure the
	// deployed auth-service JWKS endpoint through the environment.
	jwksURL := "http://auth-service:8081/.well-known/jwks.json"

	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "redis://localhost:6379"
	}

	redisKey := os.Getenv("JWKS_REDIS_KEY")
	if redisKey == "" {
		redisKey = "auth:jwks"
	}

	return Config{
		Port:        port,
		DatabaseURL: envOrDefault("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/smartdrive?sslmode=disable"),
		JWKSURL:     jwksURL,
		RedisURL:    redisURL,
		RedisKey:    redisKey,
	}
}

func envOrDefault(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
