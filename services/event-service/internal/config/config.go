package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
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

	// Object storage. S3-compatible, so the same settings reach Backblaze B2 in
	// production and LocalStack locally; the names mirror the face-recognition
	// service's so one deployment describes both.
	B2EndpointURL     string
	B2Region          string
	B2Bucket          string
	B2AccessKeyID     string
	B2SecretAccessKey string
	// AllowedBuckets bounds which buckets a message may name as a read source.
	AllowedBuckets []string
	// MaxImageSizeMB bounds a single upload. It is handed to the storage service
	// as a presign policy condition, so the size check happens before the bytes
	// land rather than after.
	MaxImageSizeMB int
	// UploadURLTTL is how long a presigned upload or download URL is valid.
	UploadURLTTL time.Duration
	// MaxUploadBatch bounds one batch of presigned URLs.
	MaxUploadBatch int

	// Queues. The peer service reads these under the same names, so one
	// deployment can describe both sides of the contract.
	SQSJobQueueURL     string
	SQSResultsQueueURL string
	SQSRegion          string
	// SQSEndpointURL is unset against real AWS; LocalStack needs the override.
	SQSEndpointURL string
	// SQSMaxMessages and SQSWaitTimeSeconds are bounded by SQS itself — ten
	// messages and twenty seconds are the service's ceilings, so a value outside
	// them is refused here rather than by a runtime error.
	SQSMaxMessages       int
	SQSWaitTimeSeconds   int
	SQSVisibilityTimeout time.Duration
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

	uploadTTL, err := time.ParseDuration(getEnv("UPLOAD_URL_TTL", "15m"))
	if err != nil {
		return nil, fmt.Errorf("invalid UPLOAD_URL_TTL: %w", err)
	}

	visibilityTimeout, err := time.ParseDuration(getEnv("SQS_VISIBILITY_TIMEOUT", "60s"))
	if err != nil {
		return nil, fmt.Errorf("invalid SQS_VISIBILITY_TIMEOUT: %w", err)
	}

	sqsMaxMessages, err := getEnvInt("SQS_MAX_MESSAGES", 10)
	if err != nil {
		return nil, err
	}

	sqsWaitTime, err := getEnvInt("SQS_WAIT_TIME_SECONDS", 20)
	if err != nil {
		return nil, err
	}

	maxImageSizeMB, err := getEnvInt("MAX_IMAGE_SIZE_MB", 20)
	if err != nil {
		return nil, err
	}

	maxUploadBatch, err := getEnvInt("MAX_UPLOAD_BATCH", 100)
	if err != nil {
		return nil, err
	}

	// The peer reads this as a JSON list, so a deployment can copy the value
	// between the two services unchanged.
	allowedBuckets := []string{}
	if raw := getEnv("S3_ALLOWED_BUCKETS", ""); raw != "" {
		if err := json.Unmarshal([]byte(raw), &allowedBuckets); err != nil {
			return nil, fmt.Errorf(`invalid S3_ALLOWED_BUCKETS: %w (want a JSON list, e.g. ["my-bucket"])`, err)
		}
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

		B2EndpointURL:     getEnv("B2_ENDPOINT_URL", ""),
		B2Region:          getEnv("B2_REGION", "us-east-1"),
		B2Bucket:          getEnv("B2_BUCKET", ""),
		B2AccessKeyID:     getEnv("B2_ACCESS_KEY_ID", ""),
		B2SecretAccessKey: getEnv("B2_SECRET_ACCESS_KEY", ""),
		AllowedBuckets:    allowedBuckets,
		MaxImageSizeMB:    maxImageSizeMB,
		UploadURLTTL:      uploadTTL,
		MaxUploadBatch:    maxUploadBatch,

		SQSJobQueueURL:       getEnv("SQS_JOB_QUEUE_URL", ""),
		SQSResultsQueueURL:   getEnv("SQS_RESULTS_QUEUE_URL", ""),
		SQSRegion:            getEnv("SQS_REGION", "us-east-1"),
		SQSEndpointURL:       getEnv("SQS_ENDPOINT_URL", ""),
		SQSMaxMessages:       sqsMaxMessages,
		SQSWaitTimeSeconds:   sqsWaitTime,
		SQSVisibilityTimeout: visibilityTimeout,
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

	if c.B2Bucket == "" {
		return fmt.Errorf("B2_BUCKET is required")
	}
	if len(c.AllowedBuckets) == 0 {
		return fmt.Errorf("S3_ALLOWED_BUCKETS is required: a JSON list of buckets this service may read")
	}
	// The bucket uploads go to has to be one we are willing to read back.
	// Otherwise every upload would be accepted and then refused at the format
	// check, which reads as a broken image rather than a broken deployment.
	if !slices.Contains(c.AllowedBuckets, c.B2Bucket) {
		return fmt.Errorf("B2_BUCKET %q is not in S3_ALLOWED_BUCKETS", c.B2Bucket)
	}
	if c.MaxImageSizeMB <= 0 {
		return fmt.Errorf("invalid MAX_IMAGE_SIZE_MB: must be positive")
	}
	if c.MaxUploadBatch <= 0 {
		return fmt.Errorf("invalid MAX_UPLOAD_BATCH: must be positive")
	}
	if c.UploadURLTTL <= 0 {
		return fmt.Errorf("invalid UPLOAD_URL_TTL: must be positive")
	}

	if c.SQSJobQueueURL == "" {
		return fmt.Errorf("SQS_JOB_QUEUE_URL is required")
	}
	if c.SQSResultsQueueURL == "" {
		return fmt.Errorf("SQS_RESULTS_QUEUE_URL is required")
	}
	// These are SQS's own ceilings, not preferences: a larger batch or a longer
	// wait is rejected by the service, and failing here says which variable.
	if c.SQSMaxMessages < 1 || c.SQSMaxMessages > 10 {
		return fmt.Errorf("invalid SQS_MAX_MESSAGES: must be between 1 and 10")
	}
	if c.SQSWaitTimeSeconds < 0 || c.SQSWaitTimeSeconds > 20 {
		return fmt.Errorf("invalid SQS_WAIT_TIME_SECONDS: must be between 0 and 20")
	}
	if c.SQSVisibilityTimeout <= 0 {
		return fmt.Errorf("invalid SQS_VISIBILITY_TIMEOUT: must be positive")
	}

	return nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvInt(key string, defaultValue int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return defaultValue, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", key, err)
	}
	return value, nil
}
