// Package smoke_test holds the tests that run the service as a service.
//
// They come in three tiers by what they need behind them, and each tier skips
// when its dependencies are absent, so a bare `go test ./...` runs the first and
// the compose test profile runs all three:
//
//	wiring      nothing        the route table and the middleware chain
//	probes      Postgres+Redis the two routes a deployment checks
//	golden      + LocalStack   upload, confirm, and the result coming back
//
// "Postgres+Redis" is what the probes tier uses, not the whole of what it asks
// the environment for: booting the service means config.Load and then app.New,
// and neither starts without a bucket name and two queue URLs — names rather
// than services, which is why that tier still needs no LocalStack anywhere. The
// two lists are in stack_test.go, one per tier, and a tier that wants to know
// where the object store and the queues are asks for that itself.
//
// The unit tests beside each package assert what a function does. These assert
// what the service is: they go through app.NewRouter and app.New, so what they
// exercise is the wiring the binary actually runs rather than a copy of it.
package smoke_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/gofiber/fiber/v3"
)

// TestTheRouteTableIsTheOneTheReadmePublishes compares what the router registers
// against the API documented in README.md.
//
// The README's table is what a client is written against, and nothing else
// checks that the two still agree: a route renamed in one and not the other
// fails for whoever calls it, in a deployment, with a 404. Registering nothing
// is also a way to pass a naive check, so this compares the whole set — a route
// that disappears fails here as loudly as one that changes.
//
// The table is read rather than restated. A copy of the list written into this
// file can only ever agree with itself, and it would go on passing for as long
// as it took somebody to notice that the README had drifted from it — which is
// the drift the name promises to catch.
func TestTheRouteTableIsTheOneTheReadmePublishes(t *testing.T) {
	want := readmeRoutes(t)
	sort.Strings(want)

	got := make([]string, 0, len(want))
	for _, route := range testutil.Router(t).GetRoutes() {
		// The group itself is registered for every method as "/v1", and the
		// middleware chain shows up as every method at "/". Neither is a route
		// the README publishes, and both would otherwise drown the comparison.
		if route.Path == "/v1" || route.Path == "/" {
			continue
		}
		// HEAD is skipped rather than compared, because fiber materialises its
		// automatic HEAD routes lazily: `startupProcess` calls
		// `ensureAutoHeadRoutesLocked` on the way into Listen or Test, so whether
		// they exist yet depends on whether anything has served a request on this
		// router. Reading the table before that happens — which is what this test
		// does — sees none of them, and an assertion that counted them would pass
		// or fail on fiber's internal timing rather than on the routes registered
		// here. HEAD is not part of the published API either way.
		if route.Method == fiber.MethodHead {
			continue
		}
		got = append(got, route.Method+" "+route.Path)
	}
	sort.Strings(got)

	if len(got) != len(want) {
		t.Fatalf("the router registers %d routes, README.md documents %d:\n got %v\nwant %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("route %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// publishedMethods are the methods the table's method column may name. Anything
// else beside a path is a table this parser no longer understands — a column
// inserted ahead of the method, a method misspelled — and reading that as "not a
// route" is how a table quietly stops being checked at all.
var publishedMethods = map[string]bool{
	fiber.MethodGet:     true,
	fiber.MethodHead:    true,
	fiber.MethodPost:    true,
	fiber.MethodPut:     true,
	fiber.MethodPatch:   true,
	fiber.MethodDelete:  true,
	fiber.MethodOptions: true,
}

// readmeRoutes reads the published route table out of README.md.
//
// A row is recognised by its shape — a backticked path in the second column —
// which is what takes the header, the separator and the document's other table
// past without matching. The rest is left to the comparison: a row whose path
// stops being backticked is not silently ignored but counted wrong, which is the
// loud failure.
func readmeRoutes(t *testing.T) []string {
	t.Helper()

	// The test's working directory is the package's, so this is the service's
	// README rather than the repository's.
	document, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatalf("read the route table out of README.md: %v", err)
	}

	var routes []string
	for number, line := range strings.Split(string(document), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			continue
		}

		cells := strings.Split(strings.Trim(line, "|"), "|")
		if len(cells) < 2 {
			continue
		}

		method := strings.TrimSpace(cells[0])
		path := strings.TrimSpace(cells[1])
		if len(path) < 2 || !strings.HasPrefix(path, "`") || !strings.HasSuffix(path, "`") {
			continue
		}
		if !publishedMethods[method] {
			t.Fatalf("README.md line %d: %q is not a method this table publishes: %s", number+1, method, line)
		}

		routes = append(routes, method+" "+routePath(strings.Trim(path, "`")))
	}

	if len(routes) == 0 {
		t.Fatal("README.md documents no routes at all — the table this test reads has changed shape")
	}
	return routes
}

// routePath places a path from the README's table in the table the router
// registers.
//
// Every path in it is relative to the prefix the prose above names — the edge
// publishes this service under /api/events, and the service serves this API
// under /v1 itself — except the two probes, which the same sentence puts at the
// service's root instead.
func routePath(path string) string {
	if path == "/health" || path == "/healthz" {
		return path
	}
	return "/v1" + path
}

// TestAPreflightIsAnsweredBeforeTheTokenCheck pins the order CORS and the token
// verifier are registered in.
//
// A browser sends a preflight with no Authorization header, because the point of
// a preflight is to ask whether the real request would be allowed. Registered
// after the verifier, every preflight is refused as unauthenticated and the
// browser reports a CORS error — which names the wrong thing entirely and sends
// whoever debugs it looking at origins.
func TestAPreflightIsAnsweredBeforeTheTokenCheck(t *testing.T) {
	router := testutil.Router(t)

	req := httptest.NewRequest(http.MethodOptions, "/v1/", nil)
	req.Header.Set(fiber.HeaderOrigin, "http://localhost:5173")
	req.Header.Set(fiber.HeaderAccessControlRequestMethod, http.MethodGet)

	resp, err := router.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("OPTIONS /v1/: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	if resp.StatusCode == fiber.StatusUnauthorized {
		t.Fatal("the preflight was refused as unauthenticated: CORS is registered after the token verifier")
	}
	if got := resp.Header.Get(fiber.HeaderAccessControlAllowOrigin); got == "" {
		t.Errorf("the preflight answered %d with no allow-origin header", resp.StatusCode)
	}
}

// sendAs drives one authenticated request through the router.
func sendAs(t *testing.T, router *fiber.App, method, path, token string) *http.Response {
	t.Helper()

	req := httptest.NewRequest(method, path, nil)
	req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)

	resp, err := router.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestTheAdminRoutesAdmitOnlyAdministrators pins which routes are administrators'
// alone, by asking them rather than by reading the route table back.
//
// A list of the routes that ought to carry the gate, compared against a list of
// the routes that do, can only ever agree with itself — and the mistake worth
// catching is a route added to that list in one place and not the other. So this
// sends the request a real ordinary user's token authorizes: the token
// testutil.AccessToken mints carries no role, which is exactly what auth-service
// issues for every account that is not an administrator, and the gate has to
// refuse it.
//
// The reads are the other half. Gating one by accident would look like
// tightening, and would instead lock every ordinary user out of the product —
// their whole part in it is reading.
// anyEvent is any well-formed event id.
//
// The gate runs before the path is read, so the value only has to be shaped like
// one — which is what lets the cases below assert a status with no database
// behind them.
const anyEvent = "8b1d0f3a-2c4e-4a6b-9d7f-1e2a3b4c5d6e"

func TestTheAdminRoutesAdmitOnlyAdministrators(t *testing.T) {
	router := testutil.Router(t)
	ordinary := testutil.AccessToken(t, smokeUser.String())

	tests := []struct {
		method string
		path   string
		// admin is whether the route is meant to be administrators' alone.
		admin bool
	}{
		{http.MethodPost, "/v1/", true},
		{http.MethodDelete, "/v1/" + anyEvent, true},
		{http.MethodPost, "/v1/" + anyEvent + "/uploads", true},
		// A GET that is nonetheless an administrator's: it reports what changed
		// during an upload, and only an administrator uploads.
		{http.MethodGet, "/v1/" + anyEvent + "/photos/stale", true},
		{http.MethodPost, "/v1/" + anyEvent + "/photos/" + anyEvent + "/complete", true},

		{http.MethodGet, "/v1/", false},
		{http.MethodGet, "/v1/" + anyEvent, false},
		{http.MethodGet, "/v1/" + anyEvent + "/photos", false},
	}

	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			resp := sendAs(t, router, test.method, test.path, ordinary)

			if test.admin && resp.StatusCode != fiber.StatusForbidden {
				t.Errorf("%s %s as an ordinary user = %d, want %d: the route is not behind RequireAdmin",
					test.method, test.path, resp.StatusCode, fiber.StatusForbidden)
			}
			if !test.admin && resp.StatusCode == fiber.StatusForbidden {
				t.Errorf("%s %s as an ordinary user = %d: a read is behind RequireAdmin, so no ordinary user can reach it",
					test.method, test.path, resp.StatusCode)
			}
		})
	}
}

// TestAnAdministratorPassesTheGuard is the half that says the guard is not
// simply turning everybody away.
//
// Every refusal above holds just as well if RequireAdmin refuses every caller
// alive. The middleware's own test seeds the request context by hand, so what it
// proves is what the middleware does with a role — not that a token
// auth-service would mint for an administrator survives the trip through the
// verifier and the guard. This one mints that token and sends it, and asserts a
// status only the handler can produce.
func TestAnAdministratorPassesTheGuard(t *testing.T) {
	router := testutil.Router(t)
	admin := testutil.AccessTokenWithRole(t, smokeUser.String(), roleAdmin)

	t.Run("a delete reaches the handler and happens", func(t *testing.T) {
		// 204 is the fake repository's answer to a delete that reached it, so
		// passing the guard and running are the same fact here.
		resp := sendAs(t, router, http.MethodDelete, "/v1/"+anyEvent, admin)
		if resp.StatusCode != fiber.StatusNoContent {
			t.Errorf("DELETE as an administrator = %d, want %d — the guard admitted nobody, or the verifier refused the token",
				resp.StatusCode, fiber.StatusNoContent)
		}
	})

	t.Run("a create reaches the handler", func(t *testing.T) {
		// A body that cannot be bound, so the answer is the handler's own
		// validation refusal rather than anything a middleware would produce:
		// 400 is unreachable without having got past both of them.
		resp := sendAs(t, router, http.MethodPost, "/v1/", admin)
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Errorf("POST as an administrator with an unreadable body = %d, want %d",
				resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}
