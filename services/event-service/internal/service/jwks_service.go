package service

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"sync"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"

	"github.com/redis/go-redis/v9"
)

const (
	// defaultRefreshInterval is used when none was configured. It is a guard
	// rather than a default: time.NewTicker panics on a non-positive duration,
	// and it would do so inside the refresh goroutine, where a panic takes the
	// process down instead of one request.
	defaultRefreshInterval = 15 * time.Minute

	// missRefreshFloor bounds how often a failed key lookup may trigger a fetch.
	// Without it, a caller presenting a token with an unknown kid would drive one
	// request to auth-service per request to us.
	missRefreshFloor = 30 * time.Second

	// maxJWKSBytes caps the response body. A key set is a few kilobytes; the cap
	// exists so a hostile or broken endpoint cannot stream into memory.
	maxJWKSBytes = 1 << 20

	// fetchTimeout bounds the whole fetch, and covers the body read as well as
	// the connection, since the decoder reads lazily.
	fetchTimeout = 3 * time.Second

	// minModulusBits is the smallest RSA modulus this service will trust.
	minModulusBits = 2048
)

// RSA public exponents must stay inside the range crypto/rsa accepts, and the
// bound is enforced here so an absurd exponent is refused as a bad key at sync
// time rather than surfacing as a 401 storm on every request.
const (
	minExponent = 3
	maxExponent = 1<<31 - 1
)

// JWK is the JSON representation stored in Redis for one signing key.
type JWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type jwksDocument struct {
	Keys []JWK `json:"keys"`
}

// JWKSService keeps auth-service's signing keys in Redis, where the JWT
// middleware reads them.
//
// The Redis client is owned by the caller: one client serves the whole process.
// There is no fallback key — if the fetch fails, the previously cached set stays
// as it is and the next refresh tries again, so a failure here can never widen
// the set of keys this service trusts.
type JWKSService struct {
	redis    *redis.Client
	key      string
	endpoint string
	interval time.Duration
	timeout  time.Duration

	mu          sync.Mutex
	lastAttempt time.Time

	// refreshing serialises the refresh a key miss triggers. Without it every
	// caller that arrives during a rotation misses the cache, declines to
	// refresh because the floor has just been stamped, and is told its token is
	// invalid — while the one caller that did refresh is still fetching.
	refreshing sync.Mutex
}

var _ interfaces.KeyStore = (*JWKSService)(nil)

func NewJWKSService(redisClient *redis.Client, redisKey, endpoint string, interval time.Duration) *JWKSService {
	if interval <= 0 {
		interval = defaultRefreshInterval
	}
	return &JWKSService{
		redis:    redisClient,
		key:      redisKey,
		endpoint: endpoint,
		interval: interval,
		timeout:  fetchTimeout,
	}
}

// Start refreshes once and then on every interval until ctx is cancelled, and
// returns a join handle: a function that returns once the refresher has stopped.
//
// Nothing here is fatal. Until keys are cached the middleware rejects tokens,
// and the first lookup that misses refreshes early rather than waiting out a
// tick — so a cold start costs one request, not one interval.
//
// The handle is what lets the process that starts this loop release the Redis
// client underneath it safely: the refresher writes the key set through that
// client, and a refresh that lands after the client is closed is a key set that
// silently stops being updated. It waits for the loop to have *returned*, so it
// must be called after ctx is cancelled — waiting on a loop whose context is
// still alive is waiting for a loop that has no reason to stop. A cancelled
// context also stops the loop from starting anything new — a tick that was
// already buffered when the cancellation arrived is discarded rather than
// served — so the wait is for the refresh that was already running and nothing
// else. Everything the loop can be in the middle of is bounded (a fetch by the
// fetch timeout, a Redis call by the client's own deadlines and the cancelled
// context), so the wait is finite.
func (s *JWKSService) Start(ctx context.Context) func() {
	stopped := make(chan struct{})
	go func() {
		// Closed by a defer rather than before the return below, so that the one
		// path out of this goroutine is the only place the handle has to be
		// closed: a handle left unclosed is a caller waiting on a loop that has
		// already ended.
		defer close(stopped)

		// Guarded per refresh: this is the one loop that parses a document fetched
		// over the network, and it runs outside any recover. A panic here would
		// kill the process rather than the refresh — and if it merely ended the
		// goroutine instead, the key set would silently stop following a rotation
		// and every token would start failing once the old keys expired.
		if err := utils.Guard("jwks: initial sync", func() error { return s.Refresh(ctx) }); err != nil {
			log.Printf("jwks: initial sync failed, serving unauthenticated until it succeeds: %v", err)
		}
		ticker := time.NewTicker(s.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// A tick that was already buffered when the context was cancelled
				// must not start a refresh, for the reason the reconciler's sweeper
				// must not start a pass either: a select with both arms ready picks
				// between them at random, so the `ctx.Done` arm above does not win
				// by being written first — and the caller who cancelled this loop is
				// entitled to close the Redis client underneath it the moment the
				// handle returns.
				//
				// The refresh this refuses is a cheap one today: Refresh stamps its
				// attempt and then fails in its fetch, because the fetch runs on the
				// context that was just cancelled and so never reaches Redis at all.
				// That is a property of the order inside Refresh rather than of this
				// loop, and not one to leave this hole resting on — put anything
				// ahead of the fetch that touches Redis and the write lands under a
				// client its owner has closed.
				if ctx.Err() != nil {
					return
				}

				if err := utils.Guard("jwks: refresh", func() error { return s.Refresh(ctx) }); err != nil {
					log.Printf("jwks: refresh failed, keeping the previous key set: %v", err)
				}
			}
		}
	}()

	return func() { <-stopped }
}

// Refresh fetches the key set and swaps it into Redis.
//
// The replacement is built under a temporary key and moved into place with
// RENAME inside one transaction, so a reader sees either the whole old set or
// the whole new one and never a partially written set.
func (s *JWKSService) Refresh(ctx context.Context) error {
	s.mu.Lock()
	s.lastAttempt = time.Now()
	s.mu.Unlock()

	document, err := fetchJWKS(ctx, s.endpoint, s.timeout)
	if err != nil {
		return fmt.Errorf("fetch JWKS from %s: %w", s.endpoint, err)
	}
	if len(document.Keys) == 0 {
		return errors.New("JWKS contains no keys")
	}

	// map[string]string, not map[string][]byte: go-redis expands only
	// map[string]interface{} and map[string]string, and anything else reaches
	// the writer's default case, which refuses it — "can't marshal
	// map[string][]uint8". The whole transaction then fails, no key is ever
	// cached, and every request 401s. The keys and values of a Redis hash are
	// strings on the wire in any case.
	values := make(map[string]string, len(document.Keys))
	for _, key := range document.Keys {
		if err := validateKey(key); err != nil {
			// One unusable key does not invalidate the set. Refusing the whole
			// document would take this service offline the day auth-service
			// publishes a second key of another type or size.
			log.Printf("jwks: skipping key %q: %v", key.Kid, err)
			continue
		}
		encoded, err := json.Marshal(key)
		if err != nil {
			return fmt.Errorf("encode key %q: %w", key.Kid, err)
		}
		values[key.Kid] = string(encoded)
	}
	if len(values) == 0 {
		return errors.New("JWKS contains no usable RS256 keys")
	}

	temporaryKey := fmt.Sprintf("%s:replacement:%d", s.key, time.Now().UnixNano())
	if _, err := s.redis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HSet(ctx, temporaryKey, values)
		pipe.Rename(ctx, temporaryKey, s.key)
		// The TTL is what lets an evicted key set heal itself. Redis runs with
		// an allkeys-lru policy, so the hash is an eviction candidate; without
		// an expiry a lost set would stay lost until someone restarted the
		// service, and with one the next refresh restores it.
		pipe.Expire(ctx, s.key, 3*s.interval)
		return nil
	}); err != nil {
		// The temporary key is unique and is safe to clean up if EXEC failed.
		_ = s.redis.Del(ctx, temporaryKey).Err()
		return fmt.Errorf("replace cached JWKS: %w", err)
	}
	return nil
}

// errNoKeysCached reports that no key set has been fetched at all.
//
// It is deliberately not interfaces.ErrKeyNotFound. That sentinel is a fact
// about the token — it named a key this service does not hold — and the
// middleware answers 401 for it. This is a fact about the service: it has never
// reached the key endpoint, so every request will fail the same way until it
// does, and a client told 401 would discard a good session and go and
// re-authenticate against the dependency that is already broken.
var errNoKeysCached = errors.New("no signing keys are cached")

// PublicKey returns the public key that verifies a token's signature.
//
// A token with no kid resolves only while exactly one key is cached, which is
// what the JWKS spec prescribes and what auth-service relied on before it began
// stamping a kid into the header.
func (s *JWKSService) PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	keys, err := s.cachedKeys(ctx)
	if err != nil {
		return nil, err
	}

	if len(keys) > 0 {
		if encoded, missErr := selectKey(keys, kid); missErr == nil {
			return parseRSAPublicKey(encoded)
		}
	}

	// Either the cache is empty or the token named a key it does not hold, and
	// both are worth one fetch: an empty cache is a cold start whose first fetch
	// failed, and a miss may be a rotation. Refreshing only on the second would
	// leave a service that never reached the key endpoint waiting out a whole
	// interval before it could authenticate anything.
	//
	// The lock is what makes that work for everyone who missed at the same
	// moment: they wait for the refresh instead of each declining it — the floor
	// was stamped moments ago — and answering 401 to a token whose key is about
	// to arrive. Serialised, so one fetch serves them all.
	s.refreshing.Lock()
	defer s.refreshing.Unlock()

	if refreshErr := s.refreshIfDue(ctx); refreshErr != nil {
		log.Printf("jwks: refresh after a key miss: %v", refreshErr)
	}

	// Re-read whether or not this caller refreshed: another may have done it
	// while this one waited on the lock.
	keys, err = s.cachedKeys(ctx)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errNoKeysCached
	}

	encoded, err := selectKey(keys, kid)
	if err != nil {
		return nil, err
	}
	return parseRSAPublicKey(encoded)
}

// KeysCached reports how many verification keys are cached.
//
// Readiness asks this rather than pinging Redis: a reachable Redis holding no key
// set leaves this service unable to authenticate anything, and a ping cannot see
// the difference.
func (s *JWKSService) KeysCached(ctx context.Context) (int, error) {
	keys, err := s.cachedKeys(ctx)
	if err != nil {
		return 0, err
	}
	return len(keys), nil
}

func (s *JWKSService) cachedKeys(ctx context.Context) (map[string]string, error) {
	values, err := s.redis.HGetAll(ctx, s.key).Result()
	if err != nil {
		return nil, fmt.Errorf("read cached JWKS: %w", err)
	}
	return values, nil
}

// refreshIfDue refreshes at most once per missRefreshFloor, so an unauthenticated
// burst of unknown kids cannot become a burst of requests to auth-service.
func (s *JWKSService) refreshIfDue(ctx context.Context) error {
	s.mu.Lock()
	if time.Since(s.lastAttempt) < missRefreshFloor {
		s.mu.Unlock()
		return nil
	}
	// Claim the slot before releasing the lock. Checking and stamping under one
	// lock is what makes the floor hold: read-then-release lets every concurrent
	// miss observe "due" and each fire its own fetch.
	s.lastAttempt = time.Now()
	s.mu.Unlock()

	return s.Refresh(ctx)
}

// selectKey picks the cached key that verifies a token: the one the token names,
// or the only cached key when the token carries no kid. With two keys published
// a kid-less token is ambiguous, and ambiguity is refused rather than guessed.
func selectKey(keys map[string]string, kid string) (string, error) {
	if kid != "" {
		encoded, ok := keys[kid]
		if !ok {
			return "", fmt.Errorf("%w: kid %q", interfaces.ErrKeyNotFound, kid)
		}
		return encoded, nil
	}
	if len(keys) != 1 {
		return "", fmt.Errorf("%w: token has no kid and %d keys are cached", interfaces.ErrKeyNotFound, len(keys))
	}
	for _, encoded := range keys {
		return encoded, nil
	}
	return "", fmt.Errorf("%w: no keys are cached", interfaces.ErrKeyNotFound)
}

// validateKey refuses a key this service must not trust, so the refusal happens
// once at sync time instead of as a failing signature on every request. A key
// that is merely unusable is skipped by the caller; it is not a reason to
// discard the rest of the document.
func validateKey(key JWK) error {
	if key.Kty != "RSA" {
		return fmt.Errorf("key type is %q, want RSA", key.Kty)
	}
	if key.Alg != "RS256" {
		return fmt.Errorf("algorithm is %q, want RS256", key.Alg)
	}
	if key.Kid == "" || key.N == "" || key.E == "" {
		return errors.New("kid, n and e are all required")
	}

	modulus, err := decodeBase64URL(key.N)
	if err != nil {
		return fmt.Errorf("decode modulus: %w", err)
	}
	if bits := new(big.Int).SetBytes(modulus).BitLen(); bits < minModulusBits {
		return fmt.Errorf("modulus is %d bits, want at least %d", bits, minModulusBits)
	}

	exponent, err := decodeBase64URL(key.E)
	if err != nil {
		return fmt.Errorf("decode exponent: %w", err)
	}
	// IsInt64 first: Int64() is defined to return the low 64 bits, so a wider
	// exponent whose low bits happen to be a valid value — 65537, say — would
	// otherwise pass and be silently truncated into a key that verifies nothing.
	value := new(big.Int).SetBytes(exponent)
	if !value.IsInt64() || value.Int64() < minExponent || value.Int64() > maxExponent {
		return fmt.Errorf("exponent is %s, want between %d and %d", value.String(), minExponent, maxExponent)
	}
	return nil
}

func parseRSAPublicKey(encoded string) (*rsa.PublicKey, error) {
	var key JWK
	if err := json.Unmarshal([]byte(encoded), &key); err != nil {
		return nil, fmt.Errorf("decode cached JWKS key: %w", err)
	}
	if err := validateKey(key); err != nil {
		return nil, fmt.Errorf("cached JWKS key %q is unusable: %w", key.Kid, err)
	}

	n, err := decodeBase64URL(key.N)
	if err != nil {
		return nil, fmt.Errorf("decode modulus: %w", err)
	}
	e, err := decodeBase64URL(key.E)
	if err != nil {
		return nil, fmt.Errorf("decode exponent: %w", err)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
}

func decodeBase64URL(value string) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(value)
	}
	return decoded, err
}

// fetchJWKS reads the key set. Redirects are refused rather than followed: the
// endpoint is named by configuration, so a redirect can only move the trust
// anchor somewhere it was not pointed at.
func fetchJWKS(ctx context.Context, endpoint string, timeout time.Duration) (jwksDocument, error) {
	var doc jwksDocument

	fetchContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(fetchContext, http.MethodGet, endpoint, nil)
	if err != nil {
		return doc, err
	}

	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(req)
	if err != nil {
		return doc, err
	}
	defer func() { _ = response.Body.Close() }()

	if response.StatusCode != http.StatusOK {
		return doc, fmt.Errorf("unexpected status %s", response.Status)
	}

	if err := json.NewDecoder(io.LimitReader(response.Body, maxJWKSBytes)).Decode(&doc); err != nil {
		return doc, fmt.Errorf("decode JWKS: %w", err)
	}
	return doc, nil
}
