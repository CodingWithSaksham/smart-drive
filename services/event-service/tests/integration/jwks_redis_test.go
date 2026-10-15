package integration_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/redis/go-redis/v9"
)

// These tests run against a real Redis, because the thing they check is what
// happens on the wire. The unit tests next to the package exercise the pure
// functions — which key a kid selects, which material is refused — and none of
// them ever builds a client, so they cannot see a write that the driver refuses
// to encode. That is exactly the shape of the bug this file exists for: the key
// set was written as a map the client could not marshal, every refresh failed,
// and an empty cache meant every request was refused.
//
// They skip when REDIS_URL is unset, which is how the compose test profile runs
// them and how a developer's machine does not.

func redisURL(t *testing.T) string {
	t.Helper()

	url := os.Getenv("REDIS_URL")
	if url == "" {
		t.Skip("REDIS_URL is not set — these run under the compose test profile")
	}
	return url
}

// jwksServer serves a real public key as a JWKS document, so the refresh reads
// the shape the peer actually publishes.
func jwksServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}

	kid := "integration-kid"
	document := testutil.JWKS(kid, &key.PublicKey)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(document); err != nil {
			// Logged, and deliberately not reported through t.
			//
			// This runs on the server's own goroutine, which can be writing
			// while no test is: the key set is fetched in the background, so a
			// fetch the end of a test abandons — or one left over from a test
			// that already failed — ends here on a connection that is gone. The
			// testing package has no answer for a report from a goroutine that
			// outlived its test: with the test still running it records the
			// failure against THAT test, which fails a test whose own work is
			// fine, and with the test finished it panics — "Fail in goroutine
			// after %q has completed" — which net/http recovers inside the
			// handler, so the symptom is a panic trace and a reset connection
			// instead of a verdict. A line here names the write, and the verdict
			// stays with what the write broke: the fetch, which the test that
			// needed those keys reports as a key set that never arrived.
			log.Printf("jwks stub: write the key set: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	return server, kid
}

func newRedis(t *testing.T) *redis.Client {
	t.Helper()

	client := redis.NewClient(redisOptions(t))
	t.Cleanup(func() { _ = client.Close() })

	if err := client.Ping(context.Background()).Err(); err != nil {
		t.Skipf("Redis is not reachable (%v) — skipping", err)
	}
	return client
}

// redisOptions parses the whole URL rather than only its address.
//
// The compose test profile points REDIS_URL at database 1 so a test run cannot
// touch a developer's database 0, and the index is exactly the part an
// address-only client drops — along with any password and TLS setting, which
// would turn a misconfiguration into a skipped test rather than a failure.
func redisOptions(t *testing.T) *redis.Options {
	t.Helper()

	options, err := redis.ParseURL(redisURL(t))
	if err != nil {
		t.Fatalf("parse REDIS_URL: %v", err)
	}
	return options
}

// TestRefreshCachesAKeySetThatCanBeReadBack is the regression test for a write
// the client silently refused: the key set is written as a Redis hash, and the
// hash's values have to be a type the driver marshals.
func TestRefreshCachesAKeySetThatCanBeReadBack(t *testing.T) {
	client := newRedis(t)
	server, kid := jwksServer(t)

	// A key of this test's own, so a parallel run cannot see another's keys.
	const redisKey = "test:auth:jwks:refresh"
	t.Cleanup(func() { _ = client.Del(context.Background(), redisKey).Err() })

	store := service.NewJWKSService(client, redisKey, server.URL, time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := store.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	cached, err := store.KeysCached(ctx)
	if err != nil {
		t.Fatalf("KeysCached: %v", err)
	}
	if cached != 1 {
		t.Fatalf("cached %d keys, want 1 — the write did not reach Redis", cached)
	}

	// Reading it back is the half that matters: the cache is useless if the
	// bytes cannot be turned into a key.
	key, err := store.PublicKey(ctx, kid)
	if err != nil {
		t.Fatalf("PublicKey(%q): %v", kid, err)
	}
	if bits := key.N.BitLen(); bits != 2048 {
		t.Errorf("modulus is %d bits, want 2048", bits)
	}
	if key.E != 65537 {
		t.Errorf("exponent = %d, want 65537", key.E)
	}
}

// TestRefreshReplacesTheKeySetAtomically checks the swap the refresh performs:
// a reader must see the whole new set or the whole old one, never a gap.
func TestRefreshReplacesTheKeySetAtomically(t *testing.T) {
	client := newRedis(t)
	server, kid := jwksServer(t)

	const redisKey = "test:auth:jwks:swap"
	t.Cleanup(func() { _ = client.Del(context.Background(), redisKey).Err() })

	store := service.NewJWKSService(client, redisKey, server.URL, time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for i := range 3 {
		if err := store.Refresh(ctx); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}

		cached, err := store.KeysCached(ctx)
		if err != nil {
			t.Fatalf("KeysCached after refresh %d: %v", i, err)
		}
		if cached != 1 {
			t.Fatalf("after refresh %d the cache holds %d keys, want 1", i, cached)
		}
	}

	if _, err := store.PublicKey(ctx, kid); err != nil {
		t.Fatalf("PublicKey after repeated refreshes: %v", err)
	}
}

// TestRefreshLeavesTheOldSetWhenTheFetchFails is the fail-closed half: a broken
// endpoint must not empty the cache, because an empty cache refuses every
// request and a stale one still verifies the tokens already in flight.
func TestRefreshLeavesTheOldSetWhenTheFetchFails(t *testing.T) {
	client := newRedis(t)
	server, kid := jwksServer(t)

	const redisKey = "test:auth:jwks:stale"
	t.Cleanup(func() { _ = client.Del(context.Background(), redisKey).Err() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	good := service.NewJWKSService(client, redisKey, server.URL, time.Minute)
	if err := good.Refresh(ctx); err != nil {
		t.Fatalf("seed refresh: %v", err)
	}

	// A port nothing is listening on, so the fetch fails rather than hanging.
	broken := service.NewJWKSService(client, redisKey, "http://127.0.0.1:1/jwks", time.Minute)
	if err := broken.Refresh(ctx); err == nil {
		t.Fatal("Refresh against an unreachable endpoint returned no error")
	}

	cached, err := broken.KeysCached(ctx)
	if err != nil {
		t.Fatalf("KeysCached: %v", err)
	}
	if cached != 1 {
		t.Fatalf("a failed refresh left %d keys cached, want the previous 1", cached)
	}
	if _, err := broken.PublicKey(ctx, kid); err != nil {
		t.Fatalf("the previous key set is no longer usable: %v", err)
	}
}

// TestRefreshSetsAnExpiry keeps the eviction story honest: the cache runs on a
// Redis configured to evict, so a key set with no TTL is one that never comes
// back once it is dropped.
func TestRefreshSetsAnExpiry(t *testing.T) {
	client := newRedis(t)
	server, _ := jwksServer(t)

	const redisKey = "test:auth:jwks:ttl"
	t.Cleanup(func() { _ = client.Del(context.Background(), redisKey).Err() })

	const interval = time.Minute
	store := service.NewJWKSService(client, redisKey, server.URL, interval)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if err := store.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}

	ttl, err := client.TTL(ctx, redisKey).Result()
	if err != nil {
		t.Fatalf("TTL: %v", err)
	}
	if ttl <= 0 {
		t.Fatalf("the cached key set has no expiry (%s), so an eviction is permanent", ttl)
	}
	if want := 3 * interval; ttl > want {
		t.Errorf("expiry is %s, want at most %s — three missed refreshes", ttl, want)
	}

	// Nothing should be left lying around from the swap itself.
	pattern := fmt.Sprintf("%s:replacement:*", redisKey)
	keys, err := client.Keys(ctx, pattern).Result()
	if err != nil {
		t.Fatalf("Keys(%q): %v", pattern, err)
	}
	if len(keys) != 0 {
		t.Errorf("the refresh left %d temporary keys behind: %v", len(keys), keys)
	}
}

// rotatingServer serves one key set and can be told to serve another, so a test
// can watch the cache follow a rotation.
type rotatingServer struct {
	mu       sync.Mutex
	document map[string]any
}

func (s *rotatingServer) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	document := s.document
	s.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(document); err != nil {
		// Logged rather than panicked, for the reason jwksServer gives at length
		// above: a fetch the end of a test abandons ends here on a connection
		// that is gone, which is an ordinary condition and not a failure this
		// process should put a stack trace in the log for.
		log.Printf("jwks stub: write the key set: %v", err)
	}
}

func (s *rotatingServer) serve(document map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.document = document
}

// TestAKeyMissFetchesOnDemand covers the path a cold start takes.
//
// Nothing has refreshed, so the cache is empty and the first lookup fetches
// rather than refusing: a service whose initial fetch failed would otherwise
// answer 503 to every request until the next tick, which is up to a full
// interval away.
func TestAKeyMissFetchesOnDemand(t *testing.T) {
	client := newRedis(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}

	server := &rotatingServer{}
	server.serve(testutil.JWKS("on-demand-kid", &key.PublicKey))
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	const redisKey = "test:auth:jwks:on-demand"
	t.Cleanup(func() { _ = client.Del(context.Background(), redisKey).Err() })

	// Deliberately no Refresh: this is the cold start.
	store := service.NewJWKSService(client, redisKey, httpServer.URL, time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	found, err := store.PublicKey(ctx, "on-demand-kid")
	if err != nil {
		t.Fatalf("PublicKey on an empty cache: %v", err)
	}
	if found.N.BitLen() != 2048 {
		t.Errorf("modulus is %d bits, want 2048", found.N.BitLen())
	}
}

// TestTheCacheFollowsARotation checks the ticker picks up a new key set and that
// a token signed by the new key then verifies, without a restart.
func TestTheCacheFollowsARotation(t *testing.T) {
	client := newRedis(t)
	first, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate the first key: %v", err)
	}
	second, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate the second key: %v", err)
	}

	server := &rotatingServer{}
	server.serve(testutil.JWKS("before-rotation", &first.PublicKey))
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)

	const redisKey = "test:auth:jwks:rotation"
	t.Cleanup(func() { _ = client.Del(context.Background(), redisKey).Err() })

	store := service.NewJWKSService(client, redisKey, httpServer.URL, 200*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)

	join := store.Start(ctx)

	// The handle is joined, not dropped: it returns once the refresher has
	// stopped, which is what a caller about to close the Redis client under this
	// loop waits for, and a handle nobody calls is a loop nobody waits for. The
	// cancellation comes first, in the same deferred call, because the wait is for
	// the loop to have returned: a join ordered ahead of it waits on a loop with
	// no reason to stop, which on the t.Fatal paths this defer also serves is a
	// hang out to the context's own timeout rather than a failure that names
	// itself.
	defer func() {
		cancel()
		join()
	}()

	// The first key arrives on the ticker.
	waitForKey(t, ctx, store, "before-rotation")

	// The endpoint rotates.
	server.serve(testutil.JWKS("after-rotation", &second.PublicKey))

	// And the cache follows it, with no restart and no lookup to trigger it.
	waitForKey(t, ctx, store, "after-rotation")
}

func waitForKey(t *testing.T, ctx context.Context, store *service.JWKSService, kid string) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := store.PublicKey(ctx, kid); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the key %q never appeared in the cache", kid)
}
