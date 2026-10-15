package unit_test

// The three probe paths answer questions of different kinds, and the difference
// is the whole point. /healthz is liveness: the process is running, so the
// orchestrator lets it live — and it therefore reaches nothing, because a
// liveness probe that fails on an unreachable dependency has a supervisor kill a
// process that was merely waiting for it. /ready, and its /health alias, is
// readiness: every dependency answers right now, so a load balancer may send it
// a request — which is why it fails while they do not, and never caches the
// verdict.
//
// Neither body may carry anything a caller has no business reading. These routes
// sit at the service root and are unauthenticated, and the failure that produces
// a 503 is exactly where a leak lives: a driver's own error names the host, the
// user and the schema. So every body is asserted to be the minimal constant it
// is meant to be — at every depth, in every verdict — and the failure's text is
// asserted to stay out of the log as well, which is the other place it lands.

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/gofiber/fiber/v3"
)

// serviceName is what cmd/api/main.go passes to the handler.
const serviceName = "auth-service"

// probeSecret is the text a real driver's failure carries: host, user, password
// and schema. It is what must reach the log and never the response.
const probeSecret = "postgres://smartdrive:hunter2@db.internal:5432/smartdrive?sslmode=disable"

// redisSecret is the same for the other dependency, so its failure path is held
// to the same rule.
const redisSecret = "redis://redis:6379/1: connection refused"

// probeSecrets are the fragments of those two no probe body may contain.
var probeSecrets = []string{
	"postgres://", "hunter2", "db.internal", "5432", "smartdrive", "sslmode",
	"redis://", "6379", "connection refused",
}

// ─── Probes, as a test describes them ────────────────────────────────────────

// answering is a probe for a dependency that is up.
func answering() func(context.Context) error {
	return func(context.Context) error { return nil }
}

// failing is a probe for a dependency that is down, reporting why.
func failing(err error) func(context.Context) error {
	return func(context.Context) error { return err }
}

// probeFailure is the shape a driver's failure arrives in: a named type whose
// text is built from the connection string it failed on. The name is the half an
// operator can be shown — %T renders it and nothing else — while the text is the
// half that carries the host, the user and sometimes the password.
type probeFailure struct{ dsn string }

func (e *probeFailure) Error() string { return "connect to " + e.dsn + ": connection refused" }

// untouchable is a probe that fails the test the moment it is reached.
//
// A liveness handler that consulted a dependency would answer 200 all the same,
// so "reaches nothing" cannot be asserted from the response — the call itself
// has to be the failure, as face-recognition's `Untouchable` double does for its
// own probe. The dependency is reported as broken as well, so a handler that
// treated it as readiness and answered 503 fails the status assertion too: the
// violation cannot pass by either route.
//
// It reports with t.Errorf, not t.Fatal, because the handler runs on the app's
// own goroutine, where t.Fatal would end the wrong one.
func untouchable(t *testing.T, dependency string) func(context.Context) error {
	t.Helper()

	return func(context.Context) error {
		t.Errorf("the liveness probe reached for %s — /healthz must touch nothing", dependency)
		return errors.New(dependency + " is down")
	}
}

// healthApp routes the three paths exactly as cmd/api/main.go does: /healthz to
// liveness, and /ready and its /health alias to the one readiness handler.
func healthApp(h *handlers.HealthHandler) *fiber.App {
	app := fiber.New()
	app.Get("/healthz", h.Live)
	app.Get("/ready", h.Check)
	app.Get("/health", h.Check)
	return app
}

// probeResult is one probe call: what it answered and what it carried.
type probeResult struct {
	status  int
	headers http.Header
	body    map[string]any
}

func callProbe(t *testing.T, app *fiber.App, path string) probeResult {
	t.Helper()

	resp := do(t, app, getReq(path))
	var body map[string]any
	readBody(t, resp, &body)

	return probeResult{status: resp.StatusCode, headers: resp.Header, body: body}
}

// assertProbe asserts the whole answer: the status, the exact body, and that
// the verdict was marked uncacheable — a cached 200 is a process reported ready
// as of when the response was minted, and a cached 503 outlives its cause.
func assertProbe(t *testing.T, path string, got probeResult, wantStatus int, want string) {
	t.Helper()

	if got.status != wantStatus {
		t.Errorf("%s: status = %d, want %d (body %v)", path, got.status, wantStatus, got.body)
	}
	if got.body["status"] != want {
		t.Errorf("%s: status = %v, want %q", path, got.body["status"], want)
	}
	assertOnlyStatusKey(t, path, got.body)

	if cacheControl := got.headers.Get("Cache-Control"); cacheControl != "no-store" {
		t.Errorf("%s: Cache-Control = %q, want no-store", path, cacheControl)
	}
}

// assertOnlyStatusKey pins the body's shape exactly. Exact and not a subset is
// the point: a subset check would pass the day someone adds "database" or
// "error" back, and it is the key set that decides what an anonymous caller
// learns about this service's internals.
func assertOnlyStatusKey(t *testing.T, path string, body map[string]any) {
	t.Helper()

	if len(body) != 1 {
		t.Errorf("%s: body = %v, want exactly one key, {status}", path, body)
	}
	if _, ok := body["status"]; !ok {
		t.Errorf("%s: body has no status key: %v", path, body)
	}
}

// stringValues returns every string in a decoded JSON body, at any depth, so a
// leak is caught wherever a later change puts it.
func stringValues(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case map[string]any:
		var out []string
		for _, item := range v {
			out = append(out, stringValues(item)...)
		}
		return out
	case []any:
		var out []string
		for _, item := range v {
			out = append(out, stringValues(item)...)
		}
		return out
	}
	return nil
}

// ─── Liveness ─────────────────────────────────────────────────────────────────

func TestLivenessIsOKWithEveryDependencyDown(t *testing.T) {
	t.Parallel()

	// Both dependencies are doubles that fail on any call, so a liveness handler
	// that reached for either fails this test instead of passing it.
	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: untouchable(t, "database"),
		Redis:    untouchable(t, "redis"),
	})

	assertProbe(t, "/healthz", callProbe(t, healthApp(h), "/healthz"), http.StatusOK, "ok")
}

// ─── Readiness ────────────────────────────────────────────────────────────────

func TestReadinessIsOKWhenEveryDependencyAnswers(t *testing.T) {
	t.Parallel()

	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: answering(),
		Redis:    answering(),
	})

	assertProbe(t, "/ready", callProbe(t, healthApp(h), "/ready"), http.StatusOK, "ok")
}

func TestReadinessIs503WhenTheDatabaseIsDown(t *testing.T) {
	t.Parallel()

	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: failing(errors.New("connection refused")),
		Redis:    answering(),
	})

	assertProbe(t, "/ready", callProbe(t, healthApp(h), "/ready"), http.StatusServiceUnavailable, "unavailable")
}

func TestReadinessIs503WhenRedisIsDown(t *testing.T) {
	t.Parallel()

	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: answering(),
		Redis:    failing(errors.New("connection refused")),
	})

	assertProbe(t, "/ready", callProbe(t, healthApp(h), "/ready"), http.StatusServiceUnavailable, "unavailable")
}

func TestReadinessIs503WhenBothAreDown(t *testing.T) {
	t.Parallel()

	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: failing(errors.New("connection refused")),
		Redis:    failing(errors.New("connection refused")),
	})

	assertProbe(t, "/ready", callProbe(t, healthApp(h), "/ready"), http.StatusServiceUnavailable, "unavailable")
}

// TestReadinessIs503WhenAProbeIsMissing covers the assembly mistake HealthProbes
// invites: it is a bare struct of two funcs, so describing one dependency and
// forgetting the other compiles, and a nil func is not a check that answers
// "fine" — it is no check at all, on the route whose whole answer is whether
// every dependency can be used right now.
//
// The alternative is what a nil call does instead: it panics, and the process
// answers 500 on /ready while /healthz keeps telling the orchestrator it is
// alive. A load balancer reads the 500 as this replica being broken in some way
// it cannot act on, and the verdict it needs — do not send traffic here — is
// exactly the 503 it did not get.
//
// Breaks if: the nil checks in Check are removed, or a missing probe is treated
// as an answering one.
func TestReadinessIs503WhenAProbeIsMissing(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		probes handlers.HealthProbes
	}{
		{"the database was never given a check", handlers.HealthProbes{Redis: answering()}},
		{"redis was never given a check", handlers.HealthProbes{Database: answering()}},
		{"neither was given a check", handlers.HealthProbes{}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			app := healthApp(handlers.NewHealthHandler(serviceName, tc.probes))

			// Both paths, because /health is the alias existing clients poll and
			// it is the same handler: a verdict that differed here would be the
			// drift TestHealthRepeatsTheReadinessVerdict exists to catch, on the
			// one input that has no responses to compare against.
			assertProbe(t, "/ready", callProbe(t, app, "/ready"), http.StatusServiceUnavailable, "unavailable")
			assertProbe(t, "/health", callProbe(t, app, "/health"), http.StatusServiceUnavailable, "unavailable")
		})
	}
}

func TestReadinessProbesAgainOnEveryRequest(t *testing.T) {
	t.Parallel()

	// No verdict is remembered in the process: a dependency that recovers is
	// reported ready on the next request, without a restart. A cached 503 is the
	// failure that outlives its cause — the process is well and stays out of the
	// load balancer's rotation.
	var up atomic.Bool
	database := func(context.Context) error {
		if up.Load() {
			return nil
		}
		return errors.New("connection refused")
	}

	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: database,
		Redis:    answering(),
	})
	app := healthApp(h)

	assertProbe(t, "/ready", callProbe(t, app, "/ready"), http.StatusServiceUnavailable, "unavailable")

	up.Store(true)

	assertProbe(t, "/ready", callProbe(t, app, "/ready"), http.StatusOK, "ok")
}

// TestHealthRepeatsTheReadinessVerdict holds the alias to being one: /health is
// routed to the readiness handler, not to a second implementation that could
// answer differently — and it is a path clients already poll, so its verdict
// must not drift from /ready's in either direction.
func TestHealthRepeatsTheReadinessVerdict(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		probes handlers.HealthProbes
	}{
		{"every dependency answers", handlers.HealthProbes{Database: answering(), Redis: answering()}},
		{"both are down", handlers.HealthProbes{
			Database: failing(errors.New("connection refused")),
			Redis:    failing(errors.New("connection refused")),
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			app := healthApp(handlers.NewHealthHandler(serviceName, tc.probes))

			ready := callProbe(t, app, "/ready")
			health := callProbe(t, app, "/health")

			if ready.status != health.status || !reflect.DeepEqual(ready.body, health.body) {
				t.Errorf("/health answered %d %v, /ready answered %d %v — one handler, one verdict",
					health.status, health.body, ready.status, ready.body)
			}
		})
	}
}

// ─── What the bodies may carry ────────────────────────────────────────────────

// TestProbeBodiesCarryNoConnectionString walks every string of every body a
// probe renders, in every verdict, and fails on the fragments of a connection
// string. Each dependency's failure path is driven on its own: only one of them
// is reported per body, so a run with both down would never render the other's.
func TestProbeBodiesCarryNoConnectionString(t *testing.T) {
	t.Parallel()

	down := []struct {
		name   string
		probes handlers.HealthProbes
	}{
		{"the database's failure", handlers.HealthProbes{
			Database: failing(errors.New(probeSecret)),
			Redis:    failing(errors.New(redisSecret)),
		}},
		{"redis's failure", handlers.HealthProbes{
			Database: answering(),
			Redis:    failing(errors.New(redisSecret)),
		}},
	}

	want := map[string]int{
		"/healthz": http.StatusOK,
		"/ready":   http.StatusServiceUnavailable,
		"/health":  http.StatusServiceUnavailable,
	}

	for _, tc := range down {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			app := healthApp(handlers.NewHealthHandler(serviceName, tc.probes))

			for path, wantStatus := range want {
				got := callProbe(t, app, path)

				if got.status != wantStatus {
					t.Errorf("%s: status = %d, want %d", path, got.status, wantStatus)
				}
				assertOnlyStatusKey(t, path, got.body)

				for _, value := range stringValues(got.body) {
					for _, fragment := range probeSecrets {
						if strings.Contains(value, fragment) {
							t.Errorf("%s: the body carries %q in %q", path, fragment, value)
						}
					}
				}
			}
		})
	}
}

// TestTheFailureIsLoggedButNotItsText pins the log line as well as the body. The
// line is the operator's, so it has to say something — which dependency failed,
// and what kind of failure it was — but a driver's connect error renders the
// connection config, password included, and this is the one route where a driver
// error is guaranteed to occur. The type name is the safe half and the only half
// that may be rendered; dropping the log line altogether would pass a test that
// only looked at the response, which is why both are asserted here.
func TestTheFailureIsLoggedButNotItsText(t *testing.T) {
	// No t.Parallel: this swaps the process-wide logger.
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	h := handlers.NewHealthHandler(serviceName, handlers.HealthProbes{
		Database: failing(&probeFailure{dsn: probeSecret}),
		Redis:    answering(),
	})

	got := callProbe(t, healthApp(h), "/ready")

	assertProbe(t, "/ready", got, http.StatusServiceUnavailable, "unavailable")

	if !strings.Contains(logged.String(), "probeFailure") {
		t.Errorf("the log names neither the dependency nor the failure's type: %q", logged.String())
	}

	// The fragments are asserted against the log and the body together: the body
	// is public, and a credential is not safe in a log either.
	for _, fragment := range probeSecrets {
		if strings.Contains(logged.String(), fragment) {
			t.Errorf("the log carries %q: %q", fragment, logged.String())
		}
		for _, value := range stringValues(got.body) {
			if strings.Contains(value, fragment) {
				t.Errorf("the body carries %q in %q", fragment, value)
			}
		}
	}
}
