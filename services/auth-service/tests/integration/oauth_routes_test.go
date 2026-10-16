package integration_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// TestOAuthRoutesAreWired drives /v1/oauth/* over HTTP against the app the
// service assembles — the same app app.New builds for a deployment.
//
// The handler's own unit tests call the handlers directly on an app of their
// own, so they prove what the handlers do and nothing about whether anything
// routes to them. This is the half a deleted line in the route table breaks:
// every group still green, and the flow 404ing in production.
//
// Google itself is not reachable from here and is not needed: the routes worth
// asserting without a live Google are the ones that decide before any network
// call — where the flow starts, and what an unauthenticated callback carrying
// someone else's state gets.
func TestOAuthRoutesAreWired(t *testing.T) {
	env := newTestEnv(t)

	// oauthStateCookie returns the state cookie the start route set. The pair —
	// the query parameter Google echoes back and the cookie the browser sends —
	// is one control split across two channels, so it is read once and used for
	// both halves below.
	oauthStateCookie := func(t *testing.T, resp *http.Response) *http.Cookie {
		t.Helper()
		for _, ck := range resp.Cookies() {
			if ck.Name == "oauth_state" {
				return ck
			}
		}
		t.Fatal("no oauth_state cookie on the redirect")
		return nil
	}

	// callback sends the request Google would send, carrying a cookie, and
	// clears the limiter's counters first for the reason get and post do: the
	// real limiter is on this route and these subtests run in parallel.
	callback := func(t *testing.T, cookie *http.Cookie, query string) *http.Response {
		t.Helper()
		if err := clearRateLimits(env.redis); err != nil {
			t.Fatalf("clear rate limits: %v", err)
		}

		req := httptest.NewRequest(http.MethodGet, "/v1/oauth/google/callback"+query, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := env.app.Test(req, fiber.TestConfig{Timeout: requestTimeout})
		if err != nil {
			t.Fatalf("GET callback: %v", err)
		}
		return resp
	}

	t.Run("GET /v1/oauth/google — 303 to Google with the state it will echo back", func(t *testing.T) {
		t.Parallel()

		resp := get(t, env, "/v1/oauth/google", "")
		mustBe(t, http.StatusSeeOther, resp.StatusCode)

		authURL, err := url.Parse(resp.Header.Get("Location"))
		if err != nil {
			t.Fatalf("Location is not a URL: %v", err)
		}
		if authURL.Host != "accounts.google.com" {
			t.Errorf("redirect host = %q, want accounts.google.com", authURL.Host)
		}

		state := authURL.Query().Get("state")
		if state == "" {
			t.Fatal("the authorization URL carries no state")
		}
		if got := oauthStateCookie(t, resp).Value; got != state {
			t.Errorf("cookie state = %q, URL state = %q — the callback compares these two", got, state)
		}
	})

	t.Run("GET /v1/oauth/google/callback — a state that was never issued is refused", func(t *testing.T) {
		t.Parallel()

		resp := callback(t, &http.Cookie{Name: "oauth_state", Value: "issued-to-someone-else"},
			"?code=stolen&state=guessed")

		mustBe(t, http.StatusSeeOther, resp.StatusCode)
		if loc := resp.Header.Get("Location"); !strings.Contains(loc, "reason=invalid_state") {
			t.Errorf("Location = %q, want the invalid_state error page", loc)
		}
	})

	t.Run("GET /v1/oauth/google/callback — no state at all is refused", func(t *testing.T) {
		t.Parallel()

		resp := callback(t, nil, "?code=stolen")

		mustBe(t, http.StatusSeeOther, resp.StatusCode)
		if loc := resp.Header.Get("Location"); !strings.Contains(loc, "reason=invalid_state") {
			t.Errorf("Location = %q, want the invalid_state error page", loc)
		}
	})

	// A callback whose state matches but which arrives with no code is what a
	// user who declined the consent screen produces. It is the one path here
	// that gets past the CSRF check, so it is the one that shows the check is a
	// check and not a blanket refusal.
	t.Run("GET /v1/oauth/google/callback — a matching state with no code lands on no_code", func(t *testing.T) {
		t.Parallel()

		start := get(t, env, "/v1/oauth/google", "")
		mustBe(t, http.StatusSeeOther, start.StatusCode)
		state := oauthStateCookie(t, start).Value

		resp := callback(t, &http.Cookie{Name: "oauth_state", Value: state},
			"?state="+url.QueryEscape(state))

		mustBe(t, http.StatusSeeOther, resp.StatusCode)
		if loc := resp.Header.Get("Location"); !strings.Contains(loc, "reason=no_code") {
			t.Errorf("Location = %q, want the no_code error page", loc)
		}
	})

	t.Run("POST /v1/oauth/exchange — an unknown code is 401", func(t *testing.T) {
		t.Parallel()

		resp := post(t, env, "/v1/oauth/exchange", map[string]string{"code": "never-issued"})
		mustBe(t, http.StatusUnauthorized, resp.StatusCode)
	})

	t.Run("POST /v1/oauth/exchange — a missing code is 400", func(t *testing.T) {
		t.Parallel()

		resp := post(t, env, "/v1/oauth/exchange", map[string]string{"code": ""})
		mustBe(t, http.StatusBadRequest, resp.StatusCode)
	})
}
