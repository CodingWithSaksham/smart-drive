package integration_test

// The rate limiter keys its counters on the address the request resolves to,
// and behind the edge that address is not the connection's peer: the peer is
// the Caddy container, the same for every caller, so a limiter that keys on it
// gives the whole internet one bucket of ten requests a minute. What these
// tests hold is the resolution itself, through the app a deployment serves —
// the real fiber config, the real middleware, the real route group.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

// testPeerAddress is the address every request carries here. app.Test serves
// over its own fake connection whose RemoteAddr is the zero address, so this —
// not the RemoteAddr on the httptest request, which app.Test ignores — is the
// peer a handler sees. It is what a trust list has to name to make the request
// arrive from a trusted proxy.
const testPeerAddress = "0.0.0.0"

// testProxyAddress stands in for Caddy's address on the compose network, and is
// deliberately not the test peer's: a trust list holding it means the request
// below arrives from an address the service does not trust.
const testProxyAddress = "172.20.0.2"

// clearRateLimits drops the limiter's counters. It exists because the limiter
// is live in this suite — ten requests a minute keyed on the placeholder peer
// above, which is one bucket for the whole package — and the suite makes far
// more requests than that. Clearing is how a test says "this is not the thing I
// am exercising"; TestRateLimitBites is where it is.
//
// The key is a known constant, rate_limit:<the address the request resolves to>,
// and every caller of this helper drives an app that trusts no proxy — so the
// one key below is the whole of the state to clear. It used to be discovered
// with KEYS, which walks the keyspace to find that string again on every request.
func clearRateLimits(client *redis.Client) error {
	return client.Del(context.Background(), "rate_limit:"+testPeerAddress).Err()
}

// assertTrustsOnly holds the assembled fiber config to the list that was asked
// for — one entry, and no widening beside it.
//
// The buckets cannot see the difference. app.Test's peer is 0.0.0.0, which is
// neither private nor loopback and is not inside 172.20.0.0/16, so an app
// configured with TrustProxyConfig{Private: true}, or with the compose subnet
// where the proxy's own address belongs, satisfies every assertion in this
// file while handing a bypass to exactly the caller the fix exists to stop.
// Those two are the misconfigurations the setting is for, and the config is the
// only place they are visible.
func assertTrustsOnly(t *testing.T, env *testEnv, want []string) {
	t.Helper()

	fiberConfig := env.app.Config()
	if !fiberConfig.TrustProxy {
		t.Fatal("the app trusts no proxy, so nothing in this test is being exercised")
	}
	if fiberConfig.ProxyHeader != fiber.HeaderXForwardedFor {
		t.Errorf("ProxyHeader = %q, want %s", fiberConfig.ProxyHeader, fiber.HeaderXForwardedFor)
	}

	trust := fiberConfig.TrustProxyConfig
	if trust.Private {
		t.Error("TrustProxyConfig.Private trusts all of RFC1918, which includes the Docker bridge gateway that a direct caller arrives from")
	}
	if trust.Loopback {
		t.Error("TrustProxyConfig.Loopback trusts every address on the host")
	}
	if trust.LinkLocal {
		t.Error("TrustProxyConfig.LinkLocal trusts every link-local address")
	}
	if trust.UnixSocket {
		t.Error("TrustProxyConfig.UnixSocket trusts every caller over a unix socket")
	}
	if !slices.Equal(trust.Proxies, want) {
		t.Errorf("TrustProxyConfig.Proxies = %v, want exactly %v", trust.Proxies, want)
	}
}

// bucketOf returns the counters the limiter is holding, keyed by the address
// each one is for.
func bucketOf(t *testing.T, client *redis.Client) map[string]int64 {
	t.Helper()

	ctx := context.Background()
	keys, err := client.Keys(ctx, "rate_limit:*").Result()
	if err != nil {
		t.Fatalf("list rate-limit keys: %v", err)
	}

	buckets := make(map[string]int64, len(keys))
	for _, key := range keys {
		count, err := client.Get(ctx, key).Int64()
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		buckets[key] = count
	}
	return buckets
}

// login drives one request through a route the limiter guards. The credentials
// are of an account that does not exist, so the handler answers 401 without
// touching a password hash and the only cost of the request is the limiter's
// own — which is what puts several of them inside one minute cheaply.
func login(t *testing.T, env *testEnv, forwardedFor string) *http.Response {
	t.Helper()

	body, err := json.Marshal(map[string]string{
		"email": "nobody@example.com", "password": "irrelevant1",
	})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if forwardedFor != "" {
		req.Header.Set(fiber.HeaderXForwardedFor, forwardedFor)
	}

	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: requestTimeout})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestRateLimitTrustsNothingByDefault is the upgrade contract: an environment
// that sets no TRUSTED_PROXIES keeps the behaviour it had before the setting
// existed. A caller's X-Forwarded-For is not believed, and every caller shares
// the one bucket the peer address gives them.
//
// That is degraded, not unsafe, and it is the half that has to stay true — a
// default that trusted something would hand a bypass to every deployment that
// upgraded without reading the release note.
func TestRateLimitTrustsNothingByDefault(t *testing.T) {
	env := newTestEnv(t)

	trust := env.app.Config().TrustProxyConfig
	switch {
	case env.app.Config().TrustProxy:
		t.Error("the app trusts proxies with no TRUSTED_PROXIES set")
	case trust.Private || trust.Loopback || trust.LinkLocal || trust.UnixSocket:
		t.Errorf("no list was configured, but trust was widened anyway: %+v", trust)
	case len(trust.Proxies) != 0:
		t.Errorf("TrustProxyConfig.Proxies = %v, want empty", trust.Proxies)
	}

	// Two requests, two different claimed addresses, one shared bucket.
	login(t, env, "198.51.100.9")
	login(t, env, "198.51.100.10")

	buckets := bucketOf(t, env.redis)
	if len(buckets) != 1 {
		t.Fatalf("buckets = %v, want exactly one shared by both callers", buckets)
	}
	if count := buckets["rate_limit:"+testPeerAddress]; count != 2 {
		t.Errorf("rate_limit:%s = %d, want 2 requests counted against the peer", testPeerAddress, count)
	}
}

// TestRateLimitSeparatesClientsBehindATrustedProxy is direction (a). With the
// proxy trusted, the address the proxy reports is the address the limiter keys
// on, and two callers through that proxy stop sharing a bucket.
func TestRateLimitSeparatesClientsBehindATrustedProxy(t *testing.T) {
	env := newTestEnvTrusting(t, []string{testPeerAddress})
	assertTrustsOnly(t, env, []string{testPeerAddress})

	login(t, env, "198.51.100.9")
	login(t, env, "198.51.100.10")
	login(t, env, "198.51.100.9") // the first caller again, to show counting continued

	buckets := bucketOf(t, env.redis)
	want := map[string]int64{
		"rate_limit:198.51.100.9":  2,
		"rate_limit:198.51.100.10": 1,
	}
	if len(buckets) != len(want) {
		t.Fatalf("buckets = %v, want %v", buckets, want)
	}
	for key, count := range want {
		if buckets[key] != count {
			t.Errorf("%s = %d, want %d (buckets: %v)", key, buckets[key], count, buckets)
		}
	}
}

// TestRateLimitIgnoresAForgeFromAnUntrustedPeer is direction (b), and it is the
// one that has to hold for the fix to be a fix rather than a wider hole. The
// proxy is configured — the app's trust is live — but this request does not
// come from it, so the header it carries is a claim from a stranger and is
// thrown away.
//
// The caller here varies its claimed address on every request. If any of them
// were believed it would have bought itself a fresh bucket each time, which is
// unlimited requests against ten a minute.
func TestRateLimitIgnoresAForgeFromAnUntrustedPeer(t *testing.T) {
	env := newTestEnvTrusting(t, []string{testProxyAddress})
	assertTrustsOnly(t, env, []string{testProxyAddress})

	for _, claimed := range []string{"198.51.100.9", "198.51.100.10", "198.51.100.11"} {
		login(t, env, claimed)
	}

	buckets := bucketOf(t, env.redis)
	if len(buckets) != 1 {
		t.Fatalf("buckets = %v, want one keyed on the real peer", buckets)
	}
	if count := buckets["rate_limit:"+testPeerAddress]; count != 3 {
		t.Errorf("rate_limit:%s = %d, want all 3 requests counted against the peer", testPeerAddress, count)
	}
}

// TestRateLimitReadsTheChainNotTheRawHeader covers what the trusted proxy
// actually sends. Caddy appends the address it saw to whatever the caller
// sent, so the header arriving here is "<caller's claim>, <real address>", and
// the value the limiter needs is the last one — the address the proxy observed
// rather than the one the caller wrote.
//
// Reading the header whole is the trap this closes: it would key on the two
// strings below as different clients, and since the caller controls the first
// half of its own header, rotating that half is a fresh bucket per request.
func TestRateLimitReadsTheChainNotTheRawHeader(t *testing.T) {
	env := newTestEnvTrusting(t, []string{testPeerAddress})
	assertTrustsOnly(t, env, []string{testPeerAddress})

	const real = "198.51.100.9"
	login(t, env, "203.0.113.7, "+real)
	login(t, env, "203.0.113.8, "+real)

	buckets := bucketOf(t, env.redis)
	if len(buckets) != 1 {
		t.Fatalf("buckets = %v, want one for %s", buckets, real)
	}
	if count := buckets["rate_limit:"+real]; count != 2 {
		t.Errorf("rate_limit:%s = %d, want 2", real, count)
	}
}

// TestRateLimitBites is the control the tests above cannot be: it fails if the
// limiter is not guarding the routes at all. Every assertion in this file is
// about which bucket a request lands in, and a route group with no limiter on
// it satisfies all of them by keeping no bucket.
//
// Ten a minute is the production ceiling, so the eleventh request inside the
// window is the one that has to be refused.
func TestRateLimitBites(t *testing.T) {
	env := newTestEnv(t)

	if err := clearRateLimits(env.redis); err != nil {
		t.Fatalf("clear rate limits: %v", err)
	}

	for i := 1; i <= 10; i++ {
		if resp := login(t, env, ""); resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("request %d of 10 was refused; the ceiling is ten a minute", i)
		}
	}

	if resp := login(t, env, ""); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the 11th request returned %d, want 429", resp.StatusCode)
	} else if retryAfter := resp.Header.Get("Retry-After"); retryAfter == "" {
		t.Error("the 429 carries no Retry-After, so a client cannot know when to come back")
	}
}

// TestRateLimitRetryAfterIsNeverNegative holds the 429 to the half of its
// documented contract a client acts on: the delay it is told to wait. A
// negative one — "retry before the request you just made" — is not something a
// client can obey.
//
// It is a guard rather than a reproduction, and it says so because the unit
// makes the difference. go-redis v9.22 reports the two sentinel TTLs as raw
// nanoseconds (command.go:1636-1639: -1 for a key with no expiry, -2 for a key
// that is not there), and time.Duration(-1).Seconds() is -1e-9, which int()
// truncates to 0 — so the header the code below set for this counter was
// already "0", not "-1". The floor is written out anyway, so a change in the
// units the library reports cannot put a negative delay on the wire. The
// counters that really did outlive their window are the other half of the same
// fix, in TestRateLimitDoesNotLeaveALockoutNothingEnds.
func TestRateLimitRetryAfterIsNeverNegative(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	// A counter already over the ceiling and with no expiry at all: the -1
	// sentinel, which is the state a counter that lost its window is in.
	key := "rate_limit:" + testPeerAddress
	if err := env.redis.Set(ctx, key, 10, 0).Err(); err != nil {
		t.Fatalf("plant a counter with no expiry: %v", err)
	}
	if ttl, err := env.redis.TTL(ctx, key).Result(); err != nil || ttl >= 0 {
		t.Fatalf("the planted counter should have no expiry (TTL = %v, err = %v) — without that this is not the sentinel case", ttl, err)
	}

	resp := login(t, env, "")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp.StatusCode)
	}

	retryAfter := resp.Header.Get("Retry-After")
	if retryAfter == "" {
		t.Fatal("the 429 carries no Retry-After")
	}
	seconds, err := strconv.Atoi(retryAfter)
	if err != nil {
		t.Fatalf("Retry-After = %q, want a number of seconds", retryAfter)
	}
	if seconds < 0 {
		t.Errorf("Retry-After = %q: a client cannot wait a negative number of seconds", retryAfter)
	}
}

// expireUnavailableHook fails EXPIRE and nothing else, which is how a partial
// Redis failure is reproduced: the INCR that counts a request still works, and
// the call that would have given the counter its window does not. It is added to
// the client the app's limiter already holds, so the request goes through the
// real middleware chain.
type expireUnavailableHook struct{}

func (expireUnavailableHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (expireUnavailableHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if strings.EqualFold(cmd.Name(), "expire") {
			return errors.New("EXPIRE is unavailable")
		}
		return next(ctx, cmd)
	}
}

func (expireUnavailableHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// TestRateLimitDoesNotLeaveALockoutNothingEnds pins what a counter with no
// window costs. The middleware increments first and sets the expiry only on the
// request that created the key, so an EXPIRE that fails leaves a count that
// nothing will ever clear: the client is refused forever, and the Retry-After
// it is handed describes an expiry that does not exist.
//
// The direction is the one the limiter already takes for a store error — serve
// the request — applied to the store failing halfway through: the counter is
// dropped, and the client that is served now is not locked out later.
func TestRateLimitDoesNotLeaveALockoutNothingEnds(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.redis.AddHook(expireUnavailableHook{})

	// Well over the ceiling: without the fix the eleventh request is refused and
	// stays refused, because the count it is compared against never expires.
	for i := 1; i <= 11; i++ {
		if resp := login(t, env, ""); resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("request %d was refused: EXPIRE failed, so the counter it is counted against can never expire", i)
		}
	}

	key := "rate_limit:" + testPeerAddress
	if n, err := env.redis.Exists(ctx, key).Result(); err != nil {
		t.Fatalf("read back %s: %v", key, err)
	} else if n != 0 {
		t.Errorf("%s survived a request whose EXPIRE failed — a counter no window will ever clear", key)
	}
}
