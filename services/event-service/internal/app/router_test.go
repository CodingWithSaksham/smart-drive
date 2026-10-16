package app_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/app"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
)

func get(t *testing.T, router *fiber.App, path string) *http.Response {
	t.Helper()

	resp, err := router.Test(httptest.NewRequest(http.MethodGet, path, nil), fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestTheRouterServesTheProbes runs the two routes that are not behind a token,
// through the real middleware chain rather than a rebuilt copy of it.
//
// Everything ahead of a handler — the timeout, the request id, the logger, CORS
// and the error handler — is registered by NewRouter, and nothing else executes
// that registration. A chain assembled inside a test would answer the same way
// while the service's own chain was missing a link.
func TestTheRouterServesTheProbes(t *testing.T) {
	router := testutil.Router(t)

	for _, path := range []string{"/healthz", "/health"} {
		if resp := get(t, router, path); resp.StatusCode != fiber.StatusOK {
			t.Errorf("GET %s = %d, want 200", path, resp.StatusCode)
		}
	}
}

// TestTheRouterGuardsTheAPIPrefix checks that the version prefix is behind the
// token check and that a request without one never reaches a handler.
//
// Every route under /v1 acts as a user, and the middleware that establishes who
// that is runs on the group: a route registered on the app instead of on the
// group would answer for nobody, and it would still pass every handler test,
// because those build their own app. The assertion is on the status alone:
// which of the two the middleware chose — 401 for a missing token, 503 for a key
// store that is down — is the middleware's own subject, and the fakes behind
// this router would answer either way.
func TestTheRouterGuardsTheAPIPrefix(t *testing.T) {
	router := testutil.Router(t)

	resp := get(t, router, "/v1/")
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Errorf("GET /v1/ with no token = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}
}

// TestTheRouterPutsTheRequestIDOnTheResponse is the observable half of the
// access log's request id.
//
// requestid.New both stores the id where the logger's ${requestid} tag reads it
// and echoes it on the response, so a header here is what shows the middleware
// is registered at all. How the response and the log line come apart — the
// header can carry an id no line ever names — is what
// TestTheAccessLogLineCarriesTheRequestID is about.
func TestTheRouterPutsTheRequestIDOnTheResponse(t *testing.T) {
	router := testutil.Router(t)

	resp := get(t, router, "/healthz")
	if resp.Header.Get(fiber.HeaderXRequestID) == "" {
		t.Error("the response carries no request id, so requestid is not registered on this router")
	}
}

// TestTheAccessLogFormatCarriesTheRequestID guards the spelling of one tag.
//
// ${requestid} is a context tag that requestid.New registers when it is
// constructed. ${locals:requestid} is the same name read from the wrong place:
// fiber v3 keeps the id in the request context, not in Locals, so that spelling
// renders an empty field forever — a log line that looks configured and carries
// nothing. Both mistakes are silent, which is what makes the format worth
// pinning somewhere. The line actually emitted is checked by
// TestTheAccessLogLineCarriesTheRequestID; this one keeps a failure pointing at
// the tag rather than at an empty field.
func TestTheAccessLogFormatCarriesTheRequestID(t *testing.T) {
	if !strings.Contains(app.AccessLogFormat, "${requestid}") {
		t.Errorf("the access log format does not carry the request id: %q", app.AccessLogFormat)
	}
	if strings.Contains(app.AccessLogFormat, "${locals:requestid}") {
		t.Errorf("the access log format reads the request id from Locals, where fiber v3 does not put it: %q", app.AccessLogFormat)
	}
}

// TestTheRouterRefusesToBeBuiltWithoutADependency pins the construction checks
// on the three fields a caller can leave out without noticing.
//
// None of them is optional and none is checked by the compiler: Keys is an
// interface and the handlers are pointers, so a RouterDeps missing one builds a
// router that compiles, boots and then answers 500 to whole routes. Without the
// checks in NewRouter these cases fail by not panicking at all, which is how an
// omission of this kind reaches a deployment.
func TestTheRouterRefusesToBeBuiltWithoutADependency(t *testing.T) {
	tests := []struct {
		name        string
		field       string
		blank       func(*app.RouterDeps)
		consequence string
	}{
		{
			name:        "key store",
			field:       "Keys",
			blank:       func(deps *app.RouterDeps) { deps.Keys = nil },
			consequence: "every request carrying a token would panic into a 500",
		},
		{
			name:        "event handler",
			field:       "Events",
			blank:       func(deps *app.RouterDeps) { deps.Events = nil },
			consequence: "every /v1 request that reached the service call would panic into a 500",
		},
		{
			// The one an operator would not see: Live reads nothing off the
			// receiver, so /healthz keeps answering 200 — the liveness probe
			// reports a healthy process — while /health panics.
			name:        "health handler",
			field:       "Health",
			blank:       func(deps *app.RouterDeps) { deps.Health = nil },
			consequence: "/healthz would answer 200 while /health panicked into a 500",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			deps := testutil.RouterDeps(t)
			test.blank(&deps)

			defer func() {
				recovered := recover()
				if recovered == nil {
					t.Errorf("NewRouter built a router with no %s: %s", test.name, test.consequence)
					return
				}
				if message := fmt.Sprint(recovered); !strings.Contains(message, test.field) {
					t.Errorf("the panic does not name the missing field %q: %v", test.field, message)
				}
			}()

			app.NewRouter(&config.Config{FrontendURL: "http://localhost:5173"}, deps)
		})
	}
}

// accessLogProbeEnv marks the process TestTheAccessLogLineCarriesTheRequestID
// re-executes itself as.
const accessLogProbeEnv = "EVENT_SERVICE_ACCESS_LOG_PROBE"

// TestTheAccessLogLineCarriesTheRequestID reads a line the router emitted and
// checks the request id is in it.
//
// What it is really checking is the order two middleware are registered in, and
// that order fails in silence. Fiber's logger compiles the format at
// construction and snapshots the tag registry with it; fiber pre-registers
// ${requestid} as a no-op stub at package init; requestid.New is what replaces
// that stub with the real reader. Register the logger first and every line
// renders an empty field — no panic, no error, and the format string still reads
// correctly, which is why TestTheAccessLogFormatCarriesTheRequestID, a grep of
// that string, cannot see it. Only the emitted line can, so this asserts on one.
//
// It runs in a process of its own because the registry is process-wide and the
// registration happens once per process: in a process that has already built a
// router, the real tag is registered for good, so a router built the wrong way
// round afterwards still snapshots it and logs the id. Beside the other router
// tests it would pass against the bug it exists to catch, while the process
// below builds the first router in one — the state a deployment boots in.
func TestTheAccessLogLineCarriesTheRequestID(t *testing.T) {
	if os.Getenv(accessLogProbeEnv) == "" {
		probe := exec.Command(os.Args[0], "-test.run=^TestTheAccessLogLineCarriesTheRequestID$")
		probe.Env = append(os.Environ(), accessLogProbeEnv+"=1")
		output, err := probe.CombinedOutput()
		// The name above is spelled out rather than derived, and a -test.run that
		// matches nothing exits successfully having tested nothing: a renamed
		// test would leave this one asserting over an empty process.
		if strings.Contains(string(output), "no tests to run") {
			t.Fatalf("the probe process ran no test at all, so this one proved nothing:\n%s", output)
		}
		if err != nil {
			t.Fatalf("a router built as the first one in its process logged no request id (%v):\n%s", err, output)
		}
		return
	}

	var line strings.Builder
	// NewRouter leaves the logger's stream unset and fiber fills it in from
	// logger.ConfigDefault.Stream as it builds the middleware, so this replaces
	// the default the construction reads rather than redirecting file
	// descriptor 1, which is what the test above warns against.
	previous := logger.ConfigDefault.Stream
	logger.ConfigDefault.Stream = &line
	t.Cleanup(func() { logger.ConfigDefault.Stream = previous })

	router := testutil.Router(t)
	resp := get(t, router, "/healthz")

	requestID := resp.Header.Get(fiber.HeaderXRequestID)
	if requestID == "" {
		t.Fatal("the response carries no request id, so there was none for the line to carry")
	}
	if !strings.Contains(line.String(), requestID) {
		t.Errorf("the access log line does not carry the request id %q: %q", requestID, line.String())
	}
}
