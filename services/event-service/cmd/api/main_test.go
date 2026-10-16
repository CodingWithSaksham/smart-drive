package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"
)

// These cover the entrypoint as the process actually runs it: config.Load, then
// app.New over the real dependencies, then Serve — the same three calls `main`
// makes, with the signal replaced by a context this test can cancel.
//
// They belong here rather than in internal/app because what they check is the
// composition, not either half. internal/app's own tests can hand it a config
// they built; only going through run() proves that a deployment's environment is
// read the way a deployment provides it, and that the process stops when it is
// asked to.

// TestTheServiceWiresStartsAndStops covers the one path nothing else can.
//
// It runs the real entrypoint with the environment the compose test profile
// provides, then cancels the context and expects it to come back. Coverage puts
// the entrypoint at zero otherwise: the handler tests construct the service
// themselves, and app's tests never bind a real port.
func TestTheServiceWiresStartsAndStops(t *testing.T) {
	// Every variable `config.Load` refuses to start without, plus the two the
	// client needs to build. A missing one is a skip rather than a failure: this
	// needs a database and a Redis, which the compose test profile supplies.
	if absent := testutil.Missing(
		"DATABASE_URL", "REDIS_URL", "JWKS_URL", "B2_BUCKET",
		"SQS_JOB_QUEUE_URL", "SQS_RESULTS_QUEUE_URL",
	); absent != "" {
		t.Skipf("%s is not set — this runs under the compose test profile", absent)
	}

	// A port the machine has just said is free, rather than 0: the readiness
	// probe below has to know where to knock, and 0 leaves the choice to the
	// kernel, where nothing outside the process can see it. Nothing owns the
	// number for the few seconds the wiring takes to bind it, which is the price
	// of being able to probe at all — and a collision surfaces as the service
	// returning a listen error, not as a probe that never gets an answer.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("no free port to start the service on: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("releasing the port before the service binds it: %v", err)
	}
	t.Setenv("PORT", strconv.Itoa(port))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- run(ctx) }()

	waitUntilServing(t, port, done)
	cancel()

	// Serve releases the pool and the Redis client before it returns, so a nil
	// here is the whole boot-then-stop path having run and not just stopped.
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("run returned %v on shutdown, want nil", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the service did not stop when its context was cancelled")
	}
}

// waitUntilServing blocks until the service answers its liveness route, and
// fails the test on a boot that gives up instead.
//
// The wait is on the answer rather than on a duration because cancelling before
// Serve reaches its select is not a request to stop: every step of the wiring
// runs on the context handed to run(), so a cancel that lands mid-boot fails
// them with context.Canceled and comes back as a shutdown failure that never
// happened. The liveness route is the earliest thing that can only happen after
// all of it succeeded: it needs the listener bound and the server serving, and
// neither is observable from here any sooner.
func waitUntilServing(t *testing.T, port int, done <-chan error) {
	t.Helper()

	// No keep-alive. Fiber's shutdown waits for its open connections to go idle,
	// and a connection this test leaves behind is one it would wait on.
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}
	target := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/healthz"

	// A ceiling for a boot that is stuck, not a wait for one that is slow: the
	// wiring bounds itself at thirty seconds, so anything past this is hung.
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := client.Get(target)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("the service answered %s with %d, want %d", target, resp.StatusCode, http.StatusOK)
			}
			return
		}

		// A connection refused is not the only way it fails to come up: run() can
		// also come back with the reason, and then there is nothing left to wait
		// for — and a reason is worth more in the failure than the dial error.
		select {
		case bootErr := <-done:
			t.Fatalf("the service returned before it was asked to stop: %v", bootErr)
		default:
		}

		if time.Now().After(deadline) {
			t.Fatalf("the service never answered %s: %v", target, err)
		}
		// The retry cadence, not the wait itself: the loop is asking the service
		// whether it is up, and the deadline above is what bounds the asking.
		time.Sleep(50 * time.Millisecond)
	}
}

// TestTheServiceRefusesToStartWithBadConfiguration covers what the entrypoint
// does with configuration it cannot work from.
//
// Each case is a deployment mistake, and the point of each is that it is caught
// here rather than at the first request: a service that starts against an
// unreachable database answers 503 to everything and looks healthy from the
// outside.
//
// Every override below is refused by config.Load, so what these cases pin is the
// entrypoint turning that into a refusal to start: the rule each one names is
// the reason run() came back, and the error it asserts says so. That is why the
// database here is one that refuses connections — nothing below reaches it, but
// a case whose rule has been deleted does, and this way it fails there at once
// with an error naming a different layer rather than by booting a service this
// test would then have to wait out. An assertion of err != nil alone cannot tell
// those two apart, and keeps passing after the rule is gone.
//
// What the wiring itself refuses is the two tests below, which have to reach a
// real dependency for their branch to happen.
func TestTheServiceRefusesToStartWithBadConfiguration(t *testing.T) {
	good := map[string]string{
		"DATABASE_URL":          "postgres://nobody:nobody@127.0.0.1:1/nothing?sslmode=disable",
		"REDIS_URL":             "redis://127.0.0.1:1",
		"JWKS_URL":              "http://auth-service:8081/.well-known/jwks.json",
		"B2_BUCKET":             "smartdrive-event-photos",
		"SQS_JOB_QUEUE_URL":     "http://localhost:4566/000000000000/job-queue",
		"SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
	}

	tests := []struct {
		name      string
		overrides map[string]string
		// wantErr carries the entrypoint's own "load config" prefix on purpose:
		// it is what separates configuration refusing to load from a dependency
		// refusing to open, which run() reports quite differently.
		wantErr string
	}{
		{
			name:      "no database configured",
			overrides: map[string]string{"DATABASE_URL": ""},
			wantErr:   "load config: DATABASE_URL is required",
		},
		{
			name:      "no key endpoint configured",
			overrides: map[string]string{"JWKS_URL": ""},
			wantErr:   "load config: JWKS_URL is required",
		},
		{
			name:      "a key endpoint that is not a URL",
			overrides: map[string]string{"JWKS_URL": "auth-service:8081/.well-known/jwks.json"},
			wantErr:   "load config: invalid JWKS_URL: scheme must be http or https",
		},
		{
			name:      "no bucket configured",
			overrides: map[string]string{"B2_BUCKET": ""},
			wantErr:   "load config: B2_BUCKET is required",
		},
		{
			name: "a bucket spelled as a URL",
			// Signed into every job, and the peer's contract refuses a location
			// with a scheme — so nothing would ever be publishable.
			overrides: map[string]string{"B2_BUCKET": "https://s3.example.com/bucket"},
			wantErr:   "load config: invalid B2_BUCKET: must be a bare bucket name",
		},
		{
			name:      "no queues configured",
			overrides: map[string]string{"SQS_JOB_QUEUE_URL": ""},
			wantErr:   "load config: SQS_JOB_QUEUE_URL is required",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for name, value := range good {
				t.Setenv(name, value)
			}
			for name, value := range test.overrides {
				t.Setenv(name, value)
			}

			err := run(context.Background())
			if err == nil {
				t.Fatal("the service started with configuration it cannot work from")
			}
			if !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("run returned %q, want it to say %q", err, test.wantErr)
			}
		})
	}
}

// TestTheServiceRefusesAnUnreachableRedis is the branch after the database: the
// pool opens and the cache does not.
func TestTheServiceRefusesAnUnreachableRedis(t *testing.T) {
	for name, value := range map[string]string{
		"DATABASE_URL":          os.Getenv("DATABASE_URL"),
		"REDIS_URL":             "redis://127.0.0.1:1",
		"JWKS_URL":              "http://auth-service:8081/.well-known/jwks.json",
		"B2_BUCKET":             "smartdrive-event-photos",
		"SQS_JOB_QUEUE_URL":     "http://localhost:4566/000000000000/job-queue",
		"SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
	} {
		if value == "" {
			t.Skip("DATABASE_URL is not set — this runs under the compose test profile")
		}
		t.Setenv(name, value)
	}

	if err := run(context.Background()); err == nil {
		t.Fatal("the service started against a Redis it cannot reach")
	}
}

// TestTheServiceRefusesAnUnreachableDatabase is the one failure that needs a
// real dependency to fail: configuration that is well formed and a database that
// refuses it.
func TestTheServiceRefusesAnUnreachableDatabase(t *testing.T) {
	for name, value := range map[string]string{
		// Port 1 is refused immediately rather than hanging, so this stays fast.
		"DATABASE_URL":          "postgres://nobody:nobody@127.0.0.1:1/nothing?sslmode=disable",
		"REDIS_URL":             "redis://redis:6379/1",
		"JWKS_URL":              "http://auth-service:8081/.well-known/jwks.json",
		"B2_BUCKET":             "smartdrive-event-photos",
		"SQS_JOB_QUEUE_URL":     "http://localhost:4566/000000000000/job-queue",
		"SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
	} {
		t.Setenv(name, value)
	}

	if err := run(context.Background()); err == nil {
		t.Fatal("the service started against a database it cannot reach")
	}
}
