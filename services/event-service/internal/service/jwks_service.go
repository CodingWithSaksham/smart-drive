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
	"sync/atomic"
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

	// parsed is the key set a successful Refresh installed, decoded once and
	// read by every request that verifies a token. Reading the hash back per
	// request is what this replaces: it costs a Redis round trip and two big.Int
	// allocations of a 2048-bit modulus on a path that runs per request, for a
	// set that changes at most once per refresh interval.
	//
	// Nil until a refresh lands in this process, which is a state with an answer
	// of its own — see cachedKey.
	//
	// It is a whole set swapped in one Store and never a map that is added to: a
	// key a rotation left out has to stop being served, and a reader has to see
	// one set or the next rather than a half-built mixture of the two. The Redis
	// hash stays the cross-replica source of truth; this is a per-process copy of
	// it, so a replica whose refresh succeeds stops serving the key that refresh
	// retired, and one that has not refreshed yet keeps serving what it holds
	// until its own next tick.
	parsed atomic.Pointer[map[string]*rsa.PublicKey]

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
// Nothing here is fatal. A replica that has not cached a set of its own yet
// answers lookups out of the hash its peers wrote, and the first lookup that
// misses even there refreshes early rather than waiting out a tick — so a cold
// start costs one request, not one interval.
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

// Refresh fetches the key set, swaps it into Redis and then into this process.
//
// The replacement is built under a temporary key and moved into place with
// RENAME inside one transaction, so a reader sees either the whole old set or
// the whole new one and never a partially written set. Both swaps are wholesale
// for the same reason: a key the new document leaves out is a key that has been
// retired, and a set that were added to instead of replaced would keep serving
// it — here, and through this hash, to every replica.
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
	parsed := make(map[string]*rsa.PublicKey, len(document.Keys))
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
		// Decoded here rather than per lookup. This is the one point at which the
		// material is known good — validateKey has just accepted it — and a
		// refusal at this point is one refresh that keeps the previous set, where
		// a refusal at lookup time is every request failing on a key the set
		// already holds.
		publicKey, err := parseJWK(key)
		if err != nil {
			// Unreachable while parseJWK only decodes what validateKey has
			// checked, and deliberately fatal rather than a skipped key: what it
			// guards is a nil in the set the middleware hands to the verifier.
			return fmt.Errorf("parse key %q: %w", key.Kid, err)
		}
		values[key.Kid] = string(encoded)
		parsed[key.Kid] = publicKey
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

	// Published to this process only once the write has landed. A refresh that
	// could not reach Redis has to leave this replica answering the way its peers
	// do, and a set swapped in ahead of the write is one only this process would
	// ever hold — for as long as it takes a later, successful refresh to cover it.
	s.parsed.Store(&parsed)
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
// It runs on every authenticated request and on none of the times a key changes,
// so the parse belongs to Refresh and the lookup is a map read: a set that is
// already decoded, verified and installed.
//
// A kid that set does not name is a rotation or a process that has not refreshed
// yet, and both cost one refresh rather than a key materialised from wherever
// this process can reach. auth-service is the authority a peer's refresh read
// too, so taking the answer from there rather than from the hash a peer wrote is
// what keeps a key this process has seen retired from coming back through a set
// that is older than the one it validated.
//
// A token with no kid resolves only while exactly one key is cached, which is
// what the JWKS spec prescribes and what auth-service relied on before it began
// stamping a kid into the header.
func (s *JWKSService) PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	key, err := s.cachedKey(ctx, kid)
	if err == nil {
		return key, nil
	}

	// Only a miss is worth a fetch. A cache that cannot be read, and a cached key
	// that is unusable, are answered the same way by auth-service — so fetching
	// on those paths would put a request to a second service behind every request
	// that is already failing.
	if !errors.Is(err, interfaces.ErrKeyNotFound) && !errors.Is(err, errNoKeysCached) {
		return nil, err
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
	key, err = s.cachedKey(ctx, kid)
	if err != nil {
		return nil, err
	}
	return key, nil
}

// cachedKey answers one lookup from the cache as it stands, without refreshing.
//
// Which of the two sources answers is the whole of the cold-start rule. The set
// a successful Refresh parsed answers while it exists. Until one has landed —
// a start whose initial sync has not finished — the Redis hash answers directly,
// so that a replica joining a running deployment authenticates from the set its
// peers already published instead of refusing every token until its own first
// tick. Reading the hash again once a refresh has landed is what this cache
// exists to stop, and it is also the one way a set a peer fetched earlier could
// put a key this process has seen retired back into service.
//
// The two ways a lookup comes back empty are told apart here because they are
// different facts: errNoKeysCached is a service with nothing to verify with,
// while interfaces.ErrKeyNotFound is a token that named a key the set does not
// hold.
func (s *JWKSService) cachedKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	if keys := s.parsed.Load(); keys != nil {
		return selectKey(*keys, kid)
	}

	values, err := s.cachedKeys(ctx)
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		return nil, errNoKeysCached
	}

	encoded, err := selectKey(values, kid)
	if err != nil {
		return nil, err
	}
	return parseRSAPublicKey(encoded)
}

// KeysCached reports how many verification keys are cached.
//
// Readiness asks this rather than pinging Redis: a reachable Redis holding no key
// set leaves this service unable to authenticate anything, and a ping cannot see
// the difference. What this process can authenticate with is the set its own
// refresh parsed, so that set answers first: the hash is an eviction candidate
// under the allkeys-lru policy the TTL above describes, and a probe reading only
// the hash would pull a replica out of rotation for a key set it is still
// verifying tokens against.
func (s *JWKSService) KeysCached(ctx context.Context) (int, error) {
	if keys := s.parsed.Load(); keys != nil {
		return len(*keys), nil
	}

	values, err := s.cachedKeys(ctx)
	if err != nil {
		return 0, err
	}
	return len(values), nil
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
//
// It is generic over what is cached because the rule is one rule, and the two
// sets it is asked about — the encoded keys the hash holds and the parsed keys a
// refresh installed — are the same keys under the same kids. A second copy of
// this function is how the two would come to disagree about the one-key case,
// which is a rule about trust rather than about encoding.
func selectKey[T any](keys map[string]T, kid string) (T, error) {
	if kid != "" {
		value, ok := keys[kid]
		if !ok {
			var zero T
			return zero, fmt.Errorf("%w: kid %q", interfaces.ErrKeyNotFound, kid)
		}
		return value, nil
	}
	if len(keys) != 1 {
		var zero T
		return zero, fmt.Errorf("%w: token has no kid and %d keys are cached", interfaces.ErrKeyNotFound, len(keys))
	}
	for _, value := range keys {
		return value, nil
	}
	var zero T
	return zero, fmt.Errorf("%w: no keys are cached", interfaces.ErrKeyNotFound)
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

// parseRSAPublicKey decodes one encoded JWK, the form the cache holds a key in.
//
// It validates again on the way in rather than trusting the writer: the hash is
// written by a refresh, but nothing guarantees that refresh was this version of
// this service, and a key materialised without the bounds check is one the
// verifier would be handed anyway.
func parseRSAPublicKey(encoded string) (*rsa.PublicKey, error) {
	var key JWK
	if err := json.Unmarshal([]byte(encoded), &key); err != nil {
		return nil, fmt.Errorf("decode cached JWKS key: %w", err)
	}
	if err := validateKey(key); err != nil {
		return nil, fmt.Errorf("cached JWKS key %q is unusable: %w", key.Kid, err)
	}
	return parseJWK(key)
}

// parseJWK turns key material validateKey has accepted into the key the
// verifier is handed.
//
// Split out of parseRSAPublicKey so a refresh decodes the JWK it already holds
// instead of round-tripping through the JSON it has just produced for Redis:
// both callers end up in the same two base64 decodes and the same two big.Int
// allocations, and this is the one place that decides what those are.
func parseJWK(key JWK) (*rsa.PublicKey, error) {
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
