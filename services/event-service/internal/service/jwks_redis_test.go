package service

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testnet"

	"github.com/redis/go-redis/v9"
)

// These tests are the half of the key store that the pure functions cannot
// reach: what it writes, what it does with an answer, and what it does when
// there is no answer at all. *redis.Client is a concrete struct, so "a Redis
// that answers" cannot be faked in Go the way the other dependencies can — the
// only way to see the store's side of a successful exchange is to speak RESP
// back at it, which is what fakeRedis below does.

// testRedisKey is the key the store is told to write, named here so the fake
// can answer HGETALL for it.
const testRedisKey = "auth:jwks"

// deadRedis points a client at a listener that accepts a connection and closes
// it at once.
//
// Every command then fails on the write or the read, which is the only shape of
// "Redis is gone" a test can produce without a Redis: the error paths below are
// otherwise reachable only by stopping a server mid-test. The retries are off on
// purpose, because what the tests below assert is the failure that reaches the
// store rather than how many attempts it took to get there.
func deadRedis(t *testing.T) *redis.Client {
	t.Helper()

	client := redis.NewClient(&redis.Options{Addr: testnet.DeadAddr(t), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// fakeRedis is an in-memory stand-in for the commands the key store issues,
// served over a real socket.
//
// It speaks RESP2 and stops at the commands the store actually sends — HSET,
// RENAME, DEL, EXPIRE, PING and HGETALL. HELLO is refused on purpose, because
// go-redis reads a Redis error there as "this server predates RESP3" and falls
// back rather than failing the connection, so one protocol is enough.
type fakeRedis struct {
	listener net.Listener

	mu     sync.Mutex
	hashes map[string]map[string]string
	seen   []string

	// refusing makes EXEC, and every command outside a transaction, answer with
	// an error: the write fails, and the commands the store sent on its way to
	// failing are still on record.
	refusing atomic.Bool
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	server := &fakeRedis{listener: listener, hashes: map[string]map[string]string{}}
	go server.serve()
	t.Cleanup(func() { _ = listener.Close() })
	return server
}

func (f *fakeRedis) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

// client returns a client aimed at this server, which is the one the store is
// built over — the store takes a client rather than opening one, so the test
// decides what it talks to.
func (f *fakeRedis) client(t *testing.T) *redis.Client {
	t.Helper()

	client := redis.NewClient(&redis.Options{Addr: f.listener.Addr().String(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// setCached seeds the hash the store reads, which is how a test starts with a
// warm cache rather than paying for a refresh it is not testing.
func (f *fakeRedis) setCached(kid, encoded string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.hashes[testRedisKey] = map[string]string{kid: encoded}
}

// cached reports what the store has written, which is what makes the write
// assertions below possible at all.
func (f *fakeRedis) cached() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()

	cached := make(map[string]string, len(f.hashes[testRedisKey]))
	for field, value := range f.hashes[testRedisKey] {
		cached[field] = value
	}
	return cached
}

// commands returns every command the server received, in order.
func (f *fakeRedis) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.seen...)
}

func (f *fakeRedis) record(command []string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.seen = append(f.seen, strings.Join(command, " "))
}

func (f *fakeRedis) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	reader := bufio.NewReader(conn)
	inTransaction := false
	var queued [][]string

	for {
		command, err := readRESPCommand(reader)
		if err != nil {
			return
		}
		f.record(command)

		name := strings.ToUpper(command[0])
		switch {
		case name == "HELLO":
			_, _ = io.WriteString(conn, "-ERR unknown command 'HELLO'\r\n")
		case name == "MULTI":
			inTransaction = true
			queued = nil
			_, _ = io.WriteString(conn, "+OK\r\n")
		case inTransaction && name != "EXEC":
			// Redis answers each queued command immediately and runs them at EXEC.
			queued = append(queued, command)
			_, _ = io.WriteString(conn, "+QUEUED\r\n")
		case name == "EXEC":
			inTransaction = false
			// The refusal lands on EXEC rather than on MULTI for a reason: a client
			// that is told MULTI failed stops reading, and the replies to the
			// commands it already sent are then left on a connection the pool hands
			// to the next caller.
			if f.refusing.Load() {
				queued = nil
				_, _ = io.WriteString(conn, "-ERR refusing to run the transaction\r\n")
				continue
			}
			reply := fmt.Sprintf("*%d\r\n", len(queued))
			for _, command := range queued {
				reply += f.apply(command)
			}
			queued = nil
			_, _ = io.WriteString(conn, reply)
		case f.refusing.Load():
			_, _ = io.WriteString(conn, "-ERR refusing every command\r\n")
		case name == "PING":
			_, _ = io.WriteString(conn, "+PONG\r\n")
		case name == "HGETALL":
			_, _ = io.WriteString(conn, f.hashReply(command))
		default:
			_, _ = io.WriteString(conn, f.apply(command))
		}
	}
}

// hashReply renders a hash the way RESP2 does: a flat array of field, value.
func (f *fakeRedis) hashReply(command []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	hash := f.hashes[command[1]]
	reply := fmt.Sprintf("*%d\r\n", 2*len(hash))
	for field, value := range hash {
		reply += fmt.Sprintf("$%d\r\n%s\r\n$%d\r\n%s\r\n", len(field), field, len(value), value)
	}
	return reply
}

// apply runs one command and returns the reply it produces.
func (f *fakeRedis) apply(command []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch strings.ToUpper(command[0]) {
	case "HSET":
		hash := f.hashes[command[1]]
		if hash == nil {
			hash = map[string]string{}
			f.hashes[command[1]] = hash
		}
		for i := 2; i+1 < len(command); i += 2 {
			hash[command[i]] = command[i+1]
		}
		return ":1\r\n"
	case "RENAME":
		// The step that publishes the new set: everything is written under a
		// temporary key and moved into place, so a reader never sees a partial set.
		f.hashes[command[2]] = f.hashes[command[1]]
		delete(f.hashes, command[1])
		return "+OK\r\n"
	case "DEL":
		for _, key := range command[1:] {
			delete(f.hashes, key)
		}
		return ":1\r\n"
	case "EXPIRE":
		return ":1\r\n"
	}
	return "+OK\r\n"
}

// readRESPCommand reads one command, which go-redis always sends as an array of
// bulk strings.
func readRESPCommand(reader *bufio.Reader) ([]string, error) {
	header, err := reader.ReadString('\n')
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(header, "*") {
		return nil, fmt.Errorf("expected an array, got %q", header)
	}

	count, err := strconv.Atoi(strings.TrimSpace(header[1:]))
	if err != nil {
		return nil, fmt.Errorf("parse array length %q: %w", header, err)
	}

	command := make([]string, 0, count)
	for range count {
		sizeHeader, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(sizeHeader[1:]))
		if err != nil {
			return nil, fmt.Errorf("parse bulk length %q: %w", sizeHeader, err)
		}

		buf := make([]byte, size+2) // the argument and its trailing CRLF
		if _, err := io.ReadFull(reader, buf); err != nil {
			return nil, err
		}
		command = append(command, string(buf[:size]))
	}
	return command, nil
}

// jwksEndpoint serves a document the way auth-service does and counts the
// requests, so a test can tell a refresh that happened from one that was
// declined.
func jwksEndpoint(t *testing.T, document jwksDocument) (string, *atomic.Int32) {
	t.Helper()

	body, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshal the JWKS document: %v", err)
	}

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	return server.URL, &requests
}

// brokenEndpoint is an endpoint that answers with a status no key set can come
// out of. Several arms below are about what the store does when the fetch
// failed, and the fetch has to fail for them to run at all.
func brokenEndpoint(t *testing.T) string {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	return server.URL
}

func TestRefreshRefusesDocumentsWithNothingToCache(t *testing.T) {
	unusable := validJWK()
	unusable.Kty = "EC"

	tests := []struct {
		name    string
		keys    []JWK
		wantErr string
	}{
		{
			name:    "the document has no keys at all",
			keys:    nil,
			wantErr: "contains no keys",
		},
		{
			// Every key unusable is not the same as an empty document: the loop
			// skipped them one at a time and what is left is still nothing to
			// cache. The nil client is what proves the refusal happens before the
			// first Redis call — a client that panics on use is only safe here if
			// nothing reaches it.
			name:    "every key in the document is unusable",
			keys:    []JWK{unusable, unusable},
			wantErr: "no usable RS256 keys",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			endpoint, _ := jwksEndpoint(t, jwksDocument{Keys: test.keys})
			store := NewJWKSService(nil, testRedisKey, endpoint, time.Hour)

			err := store.Refresh(context.Background())
			if err == nil {
				t.Fatal("Refresh() = nil, want an error")
			}
			if !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("Refresh() error = %v, want it to mention %q", err, test.wantErr)
			}
		})
	}
}

func TestRefreshCachesTheUsableKeysAndSkipsTheRest(t *testing.T) {
	// One unusable key does not invalidate the set. Refusing the whole document
	// would take this service offline the day auth-service publishes a second key
	// of another type — so this asserts the usable key is cached and the other is
	// not, which is a fact about the write rather than about the document.
	unusable := validJWK()
	unusable.Kid = "ec-kid"
	unusable.Kty = "EC"
	usable := validJWK()

	server := newFakeRedis(t)
	endpoint, _ := jwksEndpoint(t, jwksDocument{Keys: []JWK{unusable, usable}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	if err := store.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}

	cached := server.cached()
	if _, ok := cached[usable.Kid]; !ok {
		t.Errorf("cached keys = %v, want the usable key %q", cached, usable.Kid)
	}
	if _, ok := cached[unusable.Kid]; ok {
		t.Errorf("cached keys = %v, want the unusable key %q skipped", cached, unusable.Kid)
	}
}

func TestRefreshDeletesTheReplacementKeyWhenTheWriteFails(t *testing.T) {
	server := newFakeRedis(t)
	server.refusing.Store(true)
	endpoint, _ := jwksEndpoint(t, jwksDocument{Keys: []JWK{validJWK()}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	err := store.Refresh(context.Background())
	if err == nil {
		t.Fatal("Refresh() = nil, want the failed write reported")
	}
	if !strings.Contains(err.Error(), "replace cached JWKS") {
		t.Errorf("Refresh() error = %v, want it to name the failed replacement", err)
	}

	// The temporary key is unique to this attempt, and a failed refresh leaves it
	// behind unless it is cleaned up — once every interval, for as long as Redis
	// refuses writes. Comparing the two commands is what ties the delete to the
	// key this attempt created rather than to some other key entirely.
	var written, deleted string
	for _, command := range server.commands() {
		switch {
		case strings.HasPrefix(strings.ToUpper(command), "HSET "):
			written = strings.Fields(command)[1]
		case strings.HasPrefix(strings.ToUpper(command), "DEL "):
			deleted = strings.Fields(command)[1]
		}
	}
	if written == "" {
		t.Fatalf("commands = %v, want the replacement written under a temporary key", server.commands())
	}
	if deleted != written {
		t.Errorf("deleted %q, want the temporary key %q this attempt created", deleted, written)
	}
}

func TestPublicKeyServesACachedKeyWithoutFetching(t *testing.T) {
	key := validJWK()
	encoded, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}

	server := newFakeRedis(t)
	server.setCached(key.Kid, string(encoded))
	endpoint, requests := jwksEndpoint(t, jwksDocument{Keys: []JWK{key}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	parsed, err := store.PublicKey(context.Background(), key.Kid)
	if err != nil {
		t.Fatalf("PublicKey() error = %v, want nil", err)
	}
	if bits := parsed.N.BitLen(); bits != 2048 {
		t.Errorf("modulus is %d bits, want 2048", bits)
	}
	if parsed.E != 65537 {
		t.Errorf("exponent = %d, want 65537", parsed.E)
	}

	// A hit is served from the cache. Fetching on every lookup would put a
	// request to auth-service on the path of every request to this service.
	if got := requests.Load(); got != 0 {
		t.Errorf("the key endpoint saw %d requests, want 0", got)
	}

	// This store has never refreshed, which is when the hash answers: a replica
	// that has just started serves the set its peers already published instead of
	// refusing every token until its own first tick. Once a refresh lands, the set
	// that refresh parsed is what answers, and the test below this one is where
	// that is measured.
}

// hashReads counts the HGETALL commands the store has issued, which is the
// per-lookup Redis call the parsed set replaces and so the count that tells a
// lookup answered from memory from one answered from the hash.
func hashReads(commands []string) int {
	reads := 0
	for _, command := range commands {
		if strings.HasPrefix(strings.ToUpper(command), "HGETALL ") {
			reads++
		}
	}
	return reads
}

// rotatableEndpoint serves a JWKS document the test can replace, which is what a
// key rotation looks like from this side: the same configured endpoint, now
// answering with a set that no longer carries the key the previous one did.
func rotatableEndpoint(t *testing.T, document jwksDocument) (string, func(jwksDocument)) {
	t.Helper()

	var published atomic.Pointer[jwksDocument]
	published.Store(&document)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		body, err := json.Marshal(*published.Load())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)

	return server.URL, func(next jwksDocument) { published.Store(&next) }
}

// TestPublicKeyReadsTheHashOnceRatherThanPerLookup is the finding this set
// exists for. Verification runs on every authenticated request, and reading the
// hash back on each of them costs a Redis round trip, a JSON decode, two base64
// decodes and two big.Int allocations of a 2048-bit modulus — per request, for a
// set that changes at most once per refresh interval.
func TestPublicKeyReadsTheHashOnceRatherThanPerLookup(t *testing.T) {
	key := validJWK()
	server := newFakeRedis(t)
	endpoint, requests := jwksEndpoint(t, jwksDocument{Keys: []JWK{key}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	// The first lookup is the one that lands the refresh: it reads the empty
	// hash, finds nothing to start from, and pays for the fetch. Every lookup
	// after it is the state this test is about — a replica with a set in hand.
	if _, err := store.PublicKey(context.Background(), key.Kid); err != nil {
		t.Fatalf("PublicKey() error = %v, want nil", err)
	}
	warm := hashReads(server.commands())
	if warm != 1 {
		t.Fatalf("the hash was read %d times to warm the cache, want the 1 read a lookup before the first refresh costs", warm)
	}

	const lookups = 50
	for i := range lookups {
		if _, err := store.PublicKey(context.Background(), key.Kid); err != nil {
			t.Fatalf("warm lookup %d error = %v, want nil", i+1, err)
		}
	}

	if got := hashReads(server.commands()) - warm; got != 0 {
		t.Errorf("%d warm lookups read the hash %d more times, want none: the set a refresh installed is what answers them", lookups, got)
	}
	// The fetch count says it from the other side: a lookup answered from memory
	// did not go and ask auth-service either.
	if got := requests.Load(); got != 1 {
		t.Errorf("the key endpoint saw %d requests, want 1", got)
	}
}

// TestPublicKeyStopsServingARetiredKeyWhenTheRefreshLands pins what the swap has
// to keep true: a key the document no longer carries stops being served, in both
// caches at once, rather than staying readable because the set was added to
// instead of replaced.
func TestPublicKeyStopsServingARetiredKeyWhenTheRefreshLands(t *testing.T) {
	retired := validJWK()
	rotatedIn := validJWK()
	rotatedIn.Kid = "rotated-in"
	// Different material rather than the same key under a new name: what is
	// asserted below is which material is served after the rotation, and two
	// identical moduli could not tell the retired key from the new one.
	rotatedIn.N = encodeModulus(3072)

	endpoint, rotate := rotatableEndpoint(t, jwksDocument{Keys: []JWK{retired}})
	server := newFakeRedis(t)
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	// The state a replica is in when a rotation reaches it: warmed from the
	// document as it stands, with the key that is about to be retired in service.
	if _, err := store.PublicKey(context.Background(), retired.Kid); err != nil {
		t.Fatalf("PublicKey(%q) error = %v, want the key the endpoint publishes", retired.Kid, err)
	}
	reads := hashReads(server.commands())

	// auth-service retires the old key and signs with a new one. The tick that
	// follows is what makes that visible here, and a tick is something a test can
	// only take by hand: fifteen minutes do not pass inside one.
	rotate(jwksDocument{Keys: []JWK{rotatedIn}})
	if err := store.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}

	// The retired key is refused from here on. A set that had grown, or a lookup
	// that fell back to whatever the hash still held, would serve it again for as
	// long as any replica kept it in the hash.
	if _, err := store.PublicKey(context.Background(), retired.Kid); !errors.Is(err, interfaces.ErrKeyNotFound) {
		t.Errorf("PublicKey(%q) error = %v, want it refused once a refresh retired the key", retired.Kid, err)
	}

	parsed, err := store.PublicKey(context.Background(), rotatedIn.Kid)
	if err != nil {
		t.Fatalf("PublicKey(%q) error = %v, want the key the new document carries", rotatedIn.Kid, err)
	}
	if bits := parsed.N.BitLen(); bits != 3072 {
		t.Errorf("the served modulus is %d bits, want the 3072 the new key carries", bits)
	}

	// Neither lookup went near Redis, the refused one included: a miss is a
	// refresh, and a refresh that is declined must not become a cache read either.
	if got := hashReads(server.commands()) - reads; got != 0 {
		t.Errorf("the lookups after the refresh read the hash %d more times, want none", got)
	}

	// The hash the other replicas read says the same thing, since it is the
	// cross-replica source of truth: a set that still carried the retired key
	// would keep it in service on every replica whose own refresh has not landed.
	cached := server.cached()
	if _, ok := cached[retired.Kid]; ok {
		t.Errorf("the cached hash = %v, want the retired key %q gone from it", cached, retired.Kid)
	}
	if _, ok := cached[rotatedIn.Kid]; !ok {
		t.Errorf("the cached hash = %v, want the key the new document carries (%q)", cached, rotatedIn.Kid)
	}
}

// TestPublicKeyRefusesAKidlessTokenWhileTwoKeysAreCached moves the one-key rule
// onto the parsed set, which is what a lookup reads once a refresh has landed.
//
// A kid-less token against two published keys is ambiguous — the signature
// verifies under either one, and guessing wrong answers 401 to a good token half
// the time — so the spec's answer is to refuse it, and that refusal is a rule
// about trust rather than about how the cache is encoded. This is the arm that
// shows the parsed set is not exempt from it.
func TestPublicKeyRefusesAKidlessTokenWhileTwoKeysAreCached(t *testing.T) {
	first, second := validJWK(), validJWK()
	second.Kid = "second-kid"

	server := newFakeRedis(t)
	endpoint, _ := jwksEndpoint(t, jwksDocument{Keys: []JWK{first, second}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	// Warmed from the two-key document, so what the lookups below read is the
	// parsed set rather than the hash.
	if _, err := store.PublicKey(context.Background(), first.Kid); err != nil {
		t.Fatalf("PublicKey(%q) error = %v, want the key the endpoint publishes", first.Kid, err)
	}

	if _, err := store.PublicKey(context.Background(), ""); !errors.Is(err, interfaces.ErrKeyNotFound) {
		t.Errorf("PublicKey(\"\") error = %v, want it refused while two keys are cached", err)
	}
	for _, kid := range []string{first.Kid, second.Kid} {
		if _, err := store.PublicKey(context.Background(), kid); err != nil {
			t.Errorf("PublicKey(%q) error = %v, want the key the endpoint publishes", kid, err)
		}
	}
}

func TestPublicKeyServesTheKeyTheRefreshInstalled(t *testing.T) {
	// A cold cache and a token whose kid is unknown: both send the caller through
	// the refresh, and the key that arrives with it has to be readable without a
	// second attempt. This is the cold start and the rotation in one, which is why
	// the re-read after the refresh exists at all.
	key := validJWK()
	server := newFakeRedis(t)
	endpoint, requests := jwksEndpoint(t, jwksDocument{Keys: []JWK{key}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	parsed, err := store.PublicKey(context.Background(), key.Kid)
	if err != nil {
		t.Fatalf("PublicKey() error = %v, want nil", err)
	}
	if parsed.N.BitLen() != 2048 {
		t.Errorf("modulus is %d bits, want the key the refresh cached", parsed.N.BitLen())
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("the key endpoint saw %d requests, want exactly 1", got)
	}
}

func TestPublicKeyRefusesAnUnknownKidAfterARefresh(t *testing.T) {
	key := validJWK()
	encoded, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}

	server := newFakeRedis(t)
	server.setCached(key.Kid, string(encoded))
	store := NewJWKSService(server.client(t), testRedisKey, brokenEndpoint(t), time.Hour)

	// The refresh fails, so the set stays as it was: a failed refresh can only
	// ever fail closed, and the token is still refused for the same reason it was
	// refused before.
	_, err = store.PublicKey(context.Background(), "rotated-kid")
	if !errors.Is(err, interfaces.ErrKeyNotFound) {
		t.Fatalf("PublicKey() error = %v, want it to wrap interfaces.ErrKeyNotFound", err)
	}
}

func TestPublicKeyReportsAColdStart(t *testing.T) {
	server := newFakeRedis(t)
	store := NewJWKSService(server.client(t), testRedisKey, brokenEndpoint(t), time.Hour)

	// Distinct from ErrKeyNotFound on purpose: that one says the token named a
	// key this service does not hold, and the middleware answers 401. Here the
	// service has never reached the key endpoint at all, so telling a client its
	// session is bad would send it to re-authenticate against the dependency that
	// is already broken.
	_, err := store.PublicKey(context.Background(), "any-kid")
	if !errors.Is(err, errNoKeysCached) {
		t.Fatalf("PublicKey() error = %v, want errNoKeysCached", err)
	}
}

func TestPublicKeyReportsACacheThatCannotBeRead(t *testing.T) {
	store := NewJWKSService(deadRedis(t), testRedisKey, brokenEndpoint(t), time.Hour)

	// The read is the first thing every lookup does, so an unreachable Redis
	// fails here rather than at the refresh: a caller must not be told its token
	// is bad because this service cannot see its own cache.
	_, err := store.PublicKey(context.Background(), "any-kid")
	if err == nil {
		t.Fatal("PublicKey() = nil, want an error")
	}
	if !strings.Contains(err.Error(), "read cached JWKS") {
		t.Errorf("PublicKey() error = %v, want it to name the failed cache read", err)
	}
}

func TestPublicKeyRefreshesAtMostOncePerMissRefreshFloor(t *testing.T) {
	// A token naming an unknown kid is a miss, and a miss is worth one fetch. The
	// floor is what stops a burst of them — a wrong kid, or a rotation that has
	// not propagated — from becoming a burst of requests to auth-service, so the
	// second and third lookups must be answered without one.
	key := validJWK()
	server := newFakeRedis(t)
	server.setCached(key.Kid, `{}`)
	endpoint, requests := jwksEndpoint(t, jwksDocument{Keys: []JWK{key}})
	store := NewJWKSService(server.client(t), testRedisKey, endpoint, time.Hour)

	for i := range 3 {
		if _, err := store.PublicKey(context.Background(), "unknown-kid"); !errors.Is(err, interfaces.ErrKeyNotFound) {
			t.Fatalf("PublicKey() attempt %d error = %v, want interfaces.ErrKeyNotFound", i+1, err)
		}
	}

	if got := requests.Load(); got != 1 {
		t.Errorf("the key endpoint saw %d requests, want 1: the rest were inside the refresh floor", got)
	}
}

func TestKeysCachedCountsTheSetAndReportsAFailedRead(t *testing.T) {
	key := validJWK()
	encoded, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}

	server := newFakeRedis(t)
	server.setCached(key.Kid, string(encoded))
	store := NewJWKSService(server.client(t), testRedisKey, brokenEndpoint(t), time.Hour)

	cached, err := store.KeysCached(context.Background())
	if err != nil {
		t.Fatalf("KeysCached() error = %v, want nil", err)
	}
	if cached != 1 {
		t.Errorf("KeysCached() = %d, want 1", cached)
	}

	// Readiness asks this rather than pinging Redis: a reachable Redis holding no
	// key set leaves this service unable to authenticate anything, so the count
	// has to fail loudly when it cannot be read rather than report zero.
	broken := NewJWKSService(deadRedis(t), testRedisKey, brokenEndpoint(t), time.Hour)
	if _, err := broken.KeysCached(context.Background()); err == nil {
		t.Fatal("KeysCached() = nil, want an error when the cache cannot be read")
	} else if !strings.Contains(err.Error(), "read cached JWKS") {
		t.Errorf("KeysCached() error = %v, want it to name the failed cache read", err)
	}
}

func TestStartKeepsTryingAfterTheInitialSyncFails(t *testing.T) {
	var requests atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(endpoint.Close)

	// A nil client is enough: every fetch fails before anything would reach Redis,
	// and the point here is the loop rather than the store. The interval is short
	// so a tick lands inside the test instead of fifteen minutes from now.
	store := NewJWKSService(nil, testRedisKey, endpoint.URL, time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	join := store.Start(ctx)

	// Both of Start's arms log and carry on: the initial sync, and a tick that
	// failed the same way. Nothing here is fatal, so the third thing to observe
	// is that the loop is still alive to be stopped.
	deadline := time.Now().Add(5 * time.Second)
	for requests.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := requests.Load(); got < 2 {
		t.Fatalf("the key endpoint saw %d requests, want the initial sync and at least one tick", got)
	}

	cancel()

	// Cancelling does not stop a tick that was already selected, so the endpoint
	// can see one more request after cancel returns. What must not happen is the
	// next round: sampling twice, with a wait in between, is what makes this a
	// statement about the loop having noticed its context rather than about how
	// fast one request was.
	settle := func() int32 {
		time.Sleep(50 * time.Millisecond)
		return requests.Load()
	}
	settled := settle()
	if got := settle(); got != settled {
		t.Errorf("the key endpoint saw %d requests after the context was cancelled, want it to stop at %d", got, settled)
	}

	// Joined last, and joined rather than dropped: the handle is the only thing
	// that says the loop has *returned*, which is what a caller about to close the
	// client underneath it is buying. It goes here rather than in a defer because a
	// deferred join would run on the fatal path above — before the cleanup that
	// cancels, and so against a loop with no reason to stop.
	join()
}

// TestStartStartsNoRefreshAfterItsContextIsCancelled covers the refresh a
// shutdown must not start, which the tests above cannot see.
//
// A tick buffered while the loop was inside a refresh is the input the
// `ctx.Done` arm does not win on its own: with both arms ready the runtime picks
// between them at random, so a refresh the cancellation should have stopped is
// started anyway. That refresh leaves no request for a test to count — its fetch
// runs on the cancelled context, and a request whose context is already done
// never leaves the client — so what this asserts on is the loop's own record of
// the attempt, which Refresh stamps before it does anything else.
//
// One round of this is a coin flip: a run that beats the odds looks exactly like
// a loop that stopped. Rounds are what make that luck untenable — a loop that
// starts the refresh at random has to win the flip in every round, 2^rounds
// against — while a loop that never starts one passes every round.
func TestStartStartsNoRefreshAfterItsContextIsCancelled(t *testing.T) {
	// Enough rounds that a bug the runtime hides half the time cannot pass, and no
	// more: each round costs one tick's worth of parking.
	const rounds = 32

	for round := range rounds {
		// The first fetch belongs to the initial sync, which runs before the
		// ticker exists at all; the second is a tick's, and it is the one parked,
		// so that the ticker is running and buffering while the loop is inside it.
		var fetches atomic.Int32
		inRefresh := make(chan struct{})
		release := make(chan struct{})
		endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if fetches.Add(1) == 2 {
				close(inRefresh)
				<-release
			}
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(endpoint.Close)

		// A nil client is enough: every fetch fails on its status before anything
		// would reach Redis, and the point here is the loop rather than the store.
		store := NewJWKSService(nil, testRedisKey, endpoint.URL, 2*time.Millisecond)
		ctx, cancel := context.WithCancel(context.Background())
		join := store.Start(ctx)

		// Waited for, not assumed: a loop that never reached its ticker has no
		// tick buffered to race its cancellation with, and would let a broken
		// select look like a correct stop.
		select {
		case <-inRefresh:
		case <-time.After(2 * time.Second):
			cancel()
			close(release)
			t.Fatalf("round %d: the refresher never refreshed on a tick, so this test would not notice one started after the cancellation", round)
		}

		// Read while the loop is parked inside that refresh, so the stamp in hand
		// is that refresh's and nothing later can be mistaken for it.
		store.mu.Lock()
		attempt := store.lastAttempt
		store.mu.Unlock()

		// The loop is parked in a fetch and not reading its ticker, so a tick
		// lands in the ticker's one-slot buffer and waits there. Ten ticks' worth
		// of margin, because the round is only about the tick that is already
		// buffered when the cancellation arrives.
		time.Sleep(20 * time.Millisecond)
		cancel()
		close(release)

		// Joined with a deadline rather than waited on directly: a refresher that
		// never comes back is a result this test has to report, and waiting on the
		// handle is how a test hangs instead. The join is also what makes the read
		// below ordered against the loop's own writes.
		joined := make(chan struct{})
		go func() {
			join()
			close(joined)
		}()
		select {
		case <-joined:
		case <-time.After(2 * time.Second):
			t.Fatalf("round %d: the refresher never returned after its context was cancelled", round)
		}

		store.mu.Lock()
		after := store.lastAttempt
		store.mu.Unlock()

		if after.After(attempt) {
			t.Fatalf("round %d: the refresher recorded an attempt after its context was cancelled, want none: it started a refresh with its context already cancelled", round)
		}
	}
}

// TestStartReturnsOnTheCancellationRatherThanOnItsNextTick covers the arm the fix
// above leans on: the return that does not wait for a tick.
//
// The interval is what it is because a rotation is not urgent — fifteen minutes —
// and the join handle is what a shutdown waits on, so a loop that only looks at
// its context when a tick arrives holds the shutdown for up to one whole
// interval, in the sequence whose job is to close the Redis client this loop
// writes through. The hour below is the assertion rather than the setup: nothing
// that lands inside the deadline can be a tick.
func TestStartReturnsOnTheCancellationRatherThanOnItsNextTick(t *testing.T) {
	var requests atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(endpoint.Close)

	// A nil client is enough: the fetch fails on its status before anything would
	// reach Redis, and the point here is the loop rather than the store.
	store := NewJWKSService(nil, testRedisKey, endpoint.URL, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joined := make(chan struct{})
	join := store.Start(ctx)
	go func() {
		join()
		close(joined)
	}()

	// Waited for, not assumed: a loop still busy with its initial sync would be
	// stopped by the cancellation for the wrong reason, and would say nothing
	// about whether the loop notices one while it is waiting.
	deadline := time.Now().Add(5 * time.Second)
	for requests.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if requests.Load() < 1 {
		t.Fatal("the refresher never fetched its initial key set, so this test would not notice a loop that never stops")
	}

	// Checked before the cancellation, so that the return below is attributable to
	// it: a loop that returned early would satisfy that deadline without having
	// noticed anything, and the refresher has nothing to do here — no tick is due
	// for an hour.
	select {
	case <-joined:
		t.Fatal("the join handle returned with the context still alive, so the wait below would not be about the cancellation")
	case <-time.After(50 * time.Millisecond):
	}

	// Cancelled with the refresher where a shutdown finds it: waiting on its
	// select, its initial sync already failed.
	cancel()

	select {
	case <-joined:
	case <-time.After(2 * time.Second):
		t.Fatal("the refresher did not return on the cancellation: it is waiting for a tick that is an hour away, and a shutdown waits with it")
	}
}

// TestTheRefreshersJoinHandleWaitsForTheLoop covers the handle Start returns,
// which is how the process that starts this loop closes the Redis client without
// closing it under a refresh that is writing the key set through it.
//
// The endpoint refuses every fetch, so the loop fails its initial sync and waits
// at its ticker — running, and idle, which is what this loop is for most of its
// life. Both halves are checked, because either on its own is satisfied by a
// handle that is not joined to the loop at all: it must not return while nothing
// has cancelled the loop, and it must return once something has. The interval is
// an hour, so a handle that returned early could not have been waiting for a tick
// that is never coming.
func TestTheRefreshersJoinHandleWaitsForTheLoop(t *testing.T) {
	var requests atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(endpoint.Close)

	// A nil client is enough: the fetch fails before anything would reach Redis,
	// and the point here is the loop rather than the store.
	store := NewJWKSService(nil, testRedisKey, endpoint.URL, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joined := make(chan struct{})
	join := store.Start(ctx)
	go func() {
		join()
		close(joined)
	}()

	// Waited for, not assumed: without this, the only thing the first half below
	// would show is that a handle that was never going to return had not.
	deadline := time.Now().Add(5 * time.Second)
	for requests.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if requests.Load() < 1 {
		t.Fatal("the refresher never fetched, so this test would not notice a handle that never waits")
	}

	select {
	case <-joined:
		t.Fatal("the join handle returned while the refresher was still running, with nothing having cancelled it")
	case <-time.After(50 * time.Millisecond):
	}

	cancel()

	select {
	case <-joined:
	case <-time.After(5 * time.Second):
		t.Fatal("the join handle never returned after the context was cancelled")
	}
}
