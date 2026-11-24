package config_test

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
	"B2_ENDPOINT_URL",
	"B2_PUBLIC_ENDPOINT_URL",
	"B2_REGION",
	"B2_BUCKET",
	"B2_ACCESS_KEY_ID",
	"B2_SECRET_ACCESS_KEY",
	"MAX_IMAGE_SIZE_MB",
	"UPLOAD_URL_TTL",
	"MAX_UPLOAD_BATCH",
	"UPLOAD_CHECKSUM_SIGNING",
	"SQS_JOB_QUEUE_URL",
	"SQS_RESULTS_QUEUE_URL",
	"SQS_REGION",
	"SQS_ENDPOINT_URL",
	"SQS_WAIT_TIME_SECONDS",
	"SQS_VISIBILITY_TIMEOUT",
}

// requiredEnv are the variables Load fails closed without.
var requiredEnv = map[string]string{
	"DATABASE_URL":          "postgres://smartdrive:smartdrive@postgres:5432/smartdrive?sslmode=disable",
	"JWKS_URL":              "http://auth-service:8081/.well-known/jwks.json",
	"B2_BUCKET":             "smartdrive-event-photos",
	"SQS_JOB_QUEUE_URL":     "http://localstack:4566/000000000000/job-queue",
	"SQS_RESULTS_QUEUE_URL": "http://localstack:4566/000000000000/results-queue",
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
		{"B2PublicEndpointURL", cfg.B2PublicEndpointURL, ""},
		{"UploadChecksumSigning", cfg.UploadChecksumSigning, false},
	}

	for _, check := range checks {
		if check.got != check.want {
			t.Errorf("%s = %v, want %v", check.name, check.got, check.want)
		}
	}
}

func TestLoadOverrides(t *testing.T) {
	setEnv(t, map[string]string{
		"PORT":                    "9999",
		"ENVIRONMENT":             "production",
		"SERVICE_NAME":            "events",
		"DATABASE_URL":            "postgres://user:pass@db:5432/other?sslmode=require",
		"REDIS_URL":               "redis://cache:6379",
		"JWKS_REDIS_KEY":          "custom:jwks",
		"JWKS_URL":                "https://auth.smartdrive.app/.well-known/jwks.json",
		"JWKS_REFRESH_INTERVAL":   "90s",
		"FRONTEND_URL":            "https://smartdrive.app",
		"B2_BUCKET":               "smartdrive-event-photos",
		"B2_ENDPOINT_URL":         "https://s3.us-west-004.backblazeb2.com",
		"B2_PUBLIC_ENDPOINT_URL":  "http://localhost:4566",
		"B2_REGION":               "us-west-004",
		"MAX_IMAGE_SIZE_MB":       "50",
		"UPLOAD_URL_TTL":          "5m",
		"MAX_UPLOAD_BATCH":        "25",
		"UPLOAD_CHECKSUM_SIGNING": "true",
		"SQS_JOB_QUEUE_URL":       "https://sqs.us-east-1.amazonaws.com/1/jobs",
		"SQS_RESULTS_QUEUE_URL":   "https://sqs.us-east-1.amazonaws.com/1/results",
		"SQS_REGION":              "eu-west-1",
		"SQS_ENDPOINT_URL":        "http://localstack:4566",
		"SQS_MAX_MESSAGES":        "5",
		"SQS_WAIT_TIME_SECONDS":   "10",
		"SQS_VISIBILITY_TIMEOUT":  "45s",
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
		{"B2Bucket", cfg.B2Bucket, "smartdrive-event-photos"},
		{"B2EndpointURL", cfg.B2EndpointURL, "https://s3.us-west-004.backblazeb2.com"},
		{"B2PublicEndpointURL", cfg.B2PublicEndpointURL, "http://localhost:4566"},
		{"B2Region", cfg.B2Region, "us-west-004"},
		{"MaxImageSizeMB", cfg.MaxImageSizeMB, 50},
		{"UploadURLTTL", cfg.UploadURLTTL, 5 * time.Minute},
		{"MaxUploadBatch", cfg.MaxUploadBatch, 25},
		{"UploadChecksumSigning", cfg.UploadChecksumSigning, true},
		{"SQSJobQueueURL", cfg.SQSJobQueueURL, "https://sqs.us-east-1.amazonaws.com/1/jobs"},
		{"SQSResultsQueueURL", cfg.SQSResultsQueueURL, "https://sqs.us-east-1.amazonaws.com/1/results"},
		{"SQSRegion", cfg.SQSRegion, "eu-west-1"},
		{"SQSEndpointURL", cfg.SQSEndpointURL, "http://localstack:4566"},
		{"SQSWaitTimeSeconds", cfg.SQSWaitTimeSeconds, 10},
		{"SQSVisibilityTimeout", cfg.SQSVisibilityTimeout, 45 * time.Second},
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
			// A bucket spelled as a URL is signed into every job, and the peer's
			// contract refuses a location carrying a scheme — so nothing would
			// ever be publishable, and the failure would surface at the first
			// upload rather than here.
			name:      "B2_BUCKET is a URL rather than a name",
			overrides: map[string]string{"B2_BUCKET": "https://s3.example.com/bucket"},
			wantErr:   "B2_BUCKET",
		},
		{
			name:      "B2_BUCKET carries a path",
			overrides: map[string]string{"B2_BUCKET": "events/photos"},
			wantErr:   "B2_BUCKET",
		},
		{
			name:      "missing JWKS_URL",
			overrides: map[string]string{"JWKS_URL": ""},
			wantErr:   "JWKS_URL",
		},
		{
			name:      "JWKS_URL without scheme",
			overrides: map[string]string{"JWKS_URL": "auth-service:8081/.well-known/jwks.json"},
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
		{
			name:      "missing B2_BUCKET",
			overrides: map[string]string{"B2_BUCKET": ""},
			wantErr:   "B2_BUCKET",
		},
		{
			name:      "MAX_IMAGE_SIZE_MB is not a number",
			overrides: map[string]string{"MAX_IMAGE_SIZE_MB": "20MB"},
			wantErr:   "MAX_IMAGE_SIZE_MB",
		},
		{
			name:      "MAX_IMAGE_SIZE_MB is zero",
			overrides: map[string]string{"MAX_IMAGE_SIZE_MB": "0"},
			wantErr:   "MAX_IMAGE_SIZE_MB",
		},
		{
			// 2^44 MB is a number, so nothing but this ceiling refuses it — and
			// without the ceiling the byte count the wiring computes from it
			// wraps to zero, which the service reads as "nothing is small
			// enough to upload" and the store as "no limit at all".
			name:      "MAX_IMAGE_SIZE_MB past the value that still converts to bytes",
			overrides: map[string]string{"MAX_IMAGE_SIZE_MB": "17592186044416"},
			wantErr:   "MAX_IMAGE_SIZE_MB",
		},
		{
			name:      "MAX_UPLOAD_BATCH is not a number",
			overrides: map[string]string{"MAX_UPLOAD_BATCH": "many"},
			wantErr:   "MAX_UPLOAD_BATCH",
		},
		{
			// Read as off, a typo would quietly keep the download this setting exists
			// to remove; read as on, it could break every browser upload.
			name:      "UPLOAD_CHECKSUM_SIGNING is not a boolean",
			overrides: map[string]string{"UPLOAD_CHECKSUM_SIGNING": "enabled"},
			wantErr:   "UPLOAD_CHECKSUM_SIGNING",
		},
		{
			name:      "UPLOAD_URL_TTL is not a duration",
			overrides: map[string]string{"UPLOAD_URL_TTL": "soon"},
			wantErr:   "UPLOAD_URL_TTL",
		},
		{
			name:      "missing SQS_JOB_QUEUE_URL",
			overrides: map[string]string{"SQS_JOB_QUEUE_URL": ""},
			wantErr:   "SQS_JOB_QUEUE_URL",
		},
		{
			name:      "missing SQS_RESULTS_QUEUE_URL",
			overrides: map[string]string{"SQS_RESULTS_QUEUE_URL": ""},
			wantErr:   "SQS_RESULTS_QUEUE_URL",
		},
		{
			// Zero disables long polling, and an idle queue then returns an
			// empty batch immediately — a poll per network round trip.
			name:      "SQS_WAIT_TIME_SECONDS that disables long polling",
			overrides: map[string]string{"SQS_WAIT_TIME_SECONDS": "0"},
			wantErr:   "SQS_WAIT_TIME_SECONDS",
		},
		{
			// Above a second, or the value truncates to zero and SQS reads it as
			// "use the queue default", silently ignoring the setting.
			name:      "SQS_VISIBILITY_TIMEOUT under a second",
			overrides: map[string]string{"SQS_VISIBILITY_TIMEOUT": "500ms"},
			wantErr:   "SQS_VISIBILITY_TIMEOUT",
		},
		{
			// SQS refuses a receive whose visibility exceeds twelve hours.
			name:      "SQS_VISIBILITY_TIMEOUT past the SQS maximum",
			overrides: map[string]string{"SQS_VISIBILITY_TIMEOUT": "24h"},
			wantErr:   "SQS_VISIBILITY_TIMEOUT",
		},
		{
			// SigV4 refuses a signature that lives longer than seven days, and
			// refuses it at the storage service.
			name:      "UPLOAD_URL_TTL past the SigV4 maximum",
			overrides: map[string]string{"UPLOAD_URL_TTL": "720h"},
			wantErr:   "UPLOAD_URL_TTL",
		},
		{
			name:      "SQS_WAIT_TIME_SECONDS above the SQS ceiling",
			overrides: map[string]string{"SQS_WAIT_TIME_SECONDS": "21"},
			wantErr:   "SQS_WAIT_TIME_SECONDS",
		},
		{
			name:      "SQS_VISIBILITY_TIMEOUT is zero",
			overrides: map[string]string{"SQS_VISIBILITY_TIMEOUT": "0s"},
			wantErr:   "SQS_VISIBILITY_TIMEOUT",
		},
		{
			name:      "UPLOAD_URL_TTL is zero",
			overrides: map[string]string{"UPLOAD_URL_TTL": "0s"},
			wantErr:   "UPLOAD_URL_TTL",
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

// TestLoadValidatesTheStorageEndpoints: each endpoint, when set, is handed to
// the SDK as a base URL, so a malformed one would sign garbage and fail at the
// first upload. The value is never echoed — an endpoint can carry userinfo.
func TestLoadValidatesTheStorageEndpoints(t *testing.T) {
	withRequired := func(extra map[string]string) map[string]string {
		env := map[string]string{}
		for key, value := range requiredEnv {
			env[key] = value
		}
		for key, value := range extra {
			env[key] = value
		}
		return env
	}

	for _, name := range []string{"B2_ENDPOINT_URL", "B2_PUBLIC_ENDPOINT_URL"} {
		for _, bad := range []string{"localstack:4566", "ftp://s3.example.com", "https://", "/just/a/path", "http://user:hunter2@bad host/"} {
			t.Run(name+" rejects "+bad, func(t *testing.T) {
				setEnv(t, withRequired(map[string]string{name: bad}))

				_, err := config.Load()
				if err == nil {
					t.Fatalf("Load() accepted %s=%q", name, bad)
				}
				if !strings.Contains(err.Error(), name) {
					t.Errorf("Load() error = %q, want it to name %s", err, name)
				}
				if strings.Contains(err.Error(), "hunter2") || strings.Contains(err.Error(), bad) {
					t.Errorf("Load() error = %q, must not print the value", err)
				}
			})
		}

		for _, good := range []string{"http://localstack:4566", "https://s3.us-west-004.backblazeb2.com"} {
			t.Run(name+" accepts "+good, func(t *testing.T) {
				setEnv(t, withRequired(map[string]string{name: good}))

				if _, err := config.Load(); err != nil {
					t.Errorf("Load() rejected %s=%q: %v", name, good, err)
				}
			})
		}
	}
}
