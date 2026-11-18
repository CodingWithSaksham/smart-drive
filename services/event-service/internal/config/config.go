package config

import (
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The ceilings the services behind these settings actually enforce. Each one is
// a value that would sign, start and then fail at the first request.
const (
	// maxUploadURLTTL is SigV4's limit on a presigned URL's lifetime.
	maxUploadURLTTL = 7 * 24 * time.Hour
	// minVisibilityTimeout and maxVisibilityTimeout are SQS's documented bounds.
	minVisibilityTimeout = time.Second
	maxVisibilityTimeout = 12 * time.Hour
	// maxWaitTimeSeconds is SQS's ceiling on a long poll.
	maxWaitTimeSeconds = 20
)

// maxImageSizeMB is the largest MAX_IMAGE_SIZE_MB that still converts to the
// byte count it names.
//
// The setting is megabytes and everything built from it is bytes: the wiring
// reaches both the store and the service with int64(megabytes) << 20, and the
// loader accepts any positive int. Past this ceiling that shift wraps into a
// value that is not the one that was asked for: 2^44 MB arrives as 0 bytes, and
// one more than that arrives as 1 MB. Nothing downstream can tell. At zero the
// two layers also disagree about what that means — the service refuses every
// upload as too large, since a limit of zero admits none, while the store reads
// a zero as no limit at all and signs a URL with no length condition in it —
// and neither says the number was wrong. This bound is arithmetic rather than a
// ceiling any store enforces (a photo is a few megabytes); it is here so an
// absurd value is named at startup instead of quietly becoming a different one.
// Typed, and compared against an int64: the value is larger than an int on a
// 32-bit target, where the untyped constant is refused at compile time rather
// than rounded. The setting itself is an int — strconv.Atoi reads it — so the
// comparison widens the field rather than narrowing the bound.
const maxImageSizeMB int64 = math.MaxInt64 >> 20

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
	B2EndpointURL string
	// B2PublicEndpointURL, when set, is the endpoint presigned URLs are signed
	// for instead of B2EndpointURL — development only, where the browser cannot
	// resolve the compose-internal host. Empty in production.
	B2PublicEndpointURL string
	B2Region            string
	B2Bucket            string
	B2AccessKeyID       string
	B2SecretAccessKey   string
	// MaxImageSizeMB bounds a single upload. It is handed to the storage service
	// as a presign policy condition, so the size check happens before the bytes
	// land rather than after.
	MaxImageSizeMB int
	// UploadURLTTL is how long a presigned upload or download URL is valid.
	UploadURLTTL time.Duration
	// MaxUploadBatch bounds one batch of presigned URLs.
	MaxUploadBatch int
	// UploadChecksumSigning signs each new photo's SHA-256 into its presigned PUT,
	// so storage refuses other bytes and /complete need not download the object.
	// It decides new rows only: a row keeps what it was created with.
	UploadChecksumSigning bool

	// Queues. The peer service reads these under the same names, so one
	// deployment can describe both sides of the contract.
	SQSJobQueueURL     string
	SQSResultsQueueURL string
	SQSRegion          string
	// SQSEndpointURL is unset against real AWS; LocalStack needs the override.
	SQSEndpointURL string
	// SQSWaitTimeSeconds is bounded by SQS itself, so a value outside SQS's
	// range is refused here rather than by a runtime error.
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

	uploadChecksumSigning, err := getEnvBool("UPLOAD_CHECKSUM_SIGNING", false)
	if err != nil {
		return nil, err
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

		B2EndpointURL:       getEnv("B2_ENDPOINT_URL", ""),
		B2PublicEndpointURL: getEnv("B2_PUBLIC_ENDPOINT_URL", ""),
		B2Region:            getEnv("B2_REGION", "us-east-1"),
		B2Bucket:            getEnv("B2_BUCKET", ""),
		B2AccessKeyID:       getEnv("B2_ACCESS_KEY_ID", ""),
		B2SecretAccessKey:   getEnv("B2_SECRET_ACCESS_KEY", ""),
		MaxImageSizeMB:      maxImageSizeMB,
		UploadURLTTL:        uploadTTL,
		MaxUploadBatch:      maxUploadBatch,

		UploadChecksumSigning: uploadChecksumSigning,

		SQSJobQueueURL:       getEnv("SQS_JOB_QUEUE_URL", ""),
		SQSResultsQueueURL:   getEnv("SQS_RESULTS_QUEUE_URL", ""),
		SQSRegion:            getEnv("SQS_REGION", "us-east-1"),
		SQSEndpointURL:       getEnv("SQS_ENDPOINT_URL", ""),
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

	if err := validateEndpoint("B2_ENDPOINT_URL", c.B2EndpointURL); err != nil {
		return err
	}
	if err := validateEndpoint("B2_PUBLIC_ENDPOINT_URL", c.B2PublicEndpointURL); err != nil {
		return err
	}

	if c.B2Bucket == "" {
		return fmt.Errorf("B2_BUCKET is required")
	}
	// It is signed into every job and read by the peer, and the contract refuses
	// a location carrying a scheme or a separator. A bucket spelled as a URL
	// would make every job unpublishable — a failure that would otherwise appear
	// at the first upload rather than at startup.
	if strings.ContainsAny(c.B2Bucket, ":/") {
		return fmt.Errorf("invalid B2_BUCKET: must be a bare bucket name, not a URL or a path")
	}
	if c.MaxImageSizeMB <= 0 {
		return fmt.Errorf("invalid MAX_IMAGE_SIZE_MB: must be positive")
	}
	// The ceiling above, for the reason it gives: past it the byte count is not
	// the one that was configured, and nothing downstream can tell.
	if int64(c.MaxImageSizeMB) > maxImageSizeMB {
		return fmt.Errorf("invalid MAX_IMAGE_SIZE_MB: must be at most %d, the largest value whose byte count still fits in an int64", maxImageSizeMB)
	}
	if c.MaxUploadBatch <= 0 {
		return fmt.Errorf("invalid MAX_UPLOAD_BATCH: must be positive")
	}
	if c.UploadURLTTL <= 0 {
		return fmt.Errorf("invalid UPLOAD_URL_TTL: must be positive")
	}
	// SigV4 refuses a presigned URL whose lifetime exceeds seven days, and it
	// refuses it at the storage service — so the SDK signs happily, every
	// upload and every listing then fails with an authorization error, and
	// nothing in this process says why. The cap belongs here, where the value
	// has a name.
	if c.UploadURLTTL > maxUploadURLTTL {
		return fmt.Errorf("invalid UPLOAD_URL_TTL: must be at most %s, the longest a SigV4 signature may live", maxUploadURLTTL)
	}

	if c.SQSJobQueueURL == "" {
		return fmt.Errorf("SQS_JOB_QUEUE_URL is required")
	}
	if c.SQSResultsQueueURL == "" {
		return fmt.Errorf("SQS_RESULTS_QUEUE_URL is required")
	}
	// These are SQS's own ceilings, not preferences: a larger batch or a longer
	// wait is rejected by the service, and failing here says which variable.
	// At least one second: zero turns long polling off, and an idle queue then
	// returns an empty batch immediately, so the consumer polls as fast as the
	// network allows.
	if c.SQSWaitTimeSeconds < 1 || c.SQSWaitTimeSeconds > maxWaitTimeSeconds {
		return fmt.Errorf("invalid SQS_WAIT_TIME_SECONDS: must be between 1 and %d", maxWaitTimeSeconds)
	}
	// SQS's own bounds, for the same reason as the batch size above. Below a
	// second the value truncates to zero, which SQS reads as "use the queue
	// default" and the setting is silently ignored; above twelve hours every
	// receive is refused.
	if c.SQSVisibilityTimeout < minVisibilityTimeout || c.SQSVisibilityTimeout > maxVisibilityTimeout {
		return fmt.Errorf("invalid SQS_VISIBILITY_TIMEOUT: must be between %s and %s",
			minVisibilityTimeout, maxVisibilityTimeout)
	}

	return nil
}

// validateEndpoint refuses a set endpoint that is not an absolute http(s) URL
// with a host. The value is left out of the error, and so is the parser's own
// message, which quotes it: an endpoint can carry credentials.
func validateEndpoint(name, raw string) error {
	if raw == "" {
		return nil
	}
	endpoint, err := url.Parse(raw)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" {
		return fmt.Errorf("invalid %s: must be an absolute http or https URL with a host", name)
	}
	return nil
}

func getEnv(key, defaultValue string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return defaultValue
}

func getEnvBool(key string, defaultValue bool) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return defaultValue, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s: %w", key, err)
	}
	return value, nil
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
