package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
)

// The tests in this file drive what the happy-path fake in storage_test.go
// cannot reach: the argument guards, the failure arm of every operation, and the
// settings that hand control to the SDK. Each one pins the distinction a caller
// acts on — a key that is gone against a store that failed — because that is the
// difference between the handler answering 404 and answering 500.

func TestNewUsesTheSDKCredentialChainWhenNoKeysAreGiven(t *testing.T) {
	// Production hands over B2 keys, but an instance-role deployment has none to
	// hand over: an empty AccessKeyID has to mean "ask the SDK" rather than "sign
	// with nothing".
	t.Setenv("AWS_ACCESS_KEY_ID", "chain-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "chain-secret-key")
	t.Setenv("AWS_SESSION_TOKEN", "")

	store, err := New(context.Background(), Settings{
		Region:       testRegion,
		Endpoint:     testEndpoint,
		UploadURLTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	upload, err := store.PresignUpload(context.Background(), testBucket, testKey, 1024, "")
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}

	parsed, err := url.Parse(upload.URL)
	if err != nil {
		t.Fatalf("URL %q does not parse: %v", upload.URL, err)
	}
	// The credential in the signature names the key that signed it, so this is
	// what proves the chain was consulted rather than the settings ignored.
	if got := parsed.Query().Get("X-Amz-Credential"); !strings.HasPrefix(got, "chain-access-key/") {
		t.Fatalf("X-Amz-Credential = %q, want the key the SDK chain resolves", got)
	}
}

func TestNewWithoutAnEndpointSignsAgainstAWS(t *testing.T) {
	// An empty endpoint is how a deployment talks to AWS itself. Finding that out
	// must not dial anything: presigning is offline, so this stays a unit test.
	store, err := New(context.Background(), Settings{
		Region:          testRegion,
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		UploadURLTTL:    time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	upload, err := store.PresignUpload(context.Background(), testBucket, testKey, 1024, "")
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}

	parsed, err := url.Parse(upload.URL)
	if err != nil {
		t.Fatalf("URL %q does not parse: %v", upload.URL, err)
	}
	if parsed.Scheme != "https" {
		t.Fatalf("scheme = %q, want https against AWS", parsed.Scheme)
	}
	if !strings.HasSuffix(parsed.Host, "amazonaws.com") {
		t.Fatalf("host = %q, want an AWS S3 endpoint", parsed.Host)
	}
	if !strings.Contains(upload.URL, testBucket) {
		t.Fatalf("URL %q does not address %q", upload.URL, testBucket)
	}
}

func TestPresignUploadReportsASigningFailure(t *testing.T) {
	// A store with nothing to sign with cannot hand the browser a URL: an unsigned
	// PUT is one the store rejects, and a client that receives it uploads nothing
	// and reports success.
	store := newStoreWithoutCredentials(t)

	_, err := store.PresignUpload(context.Background(), testBucket, testKey, 1024, "")
	if err == nil {
		t.Fatal("PresignUpload without credentials returned no error")
	}
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a signing failure was reported as a missing object")
	}
	if !strings.Contains(err.Error(), testKey) {
		t.Fatalf("error = %v, want it to name %q", err, testKey)
	}
}

func TestPresignDownloadRejectsAnEmptyKey(t *testing.T) {
	store := newTestStore(t, testEndpoint)

	// An empty key would sign a URL for the bucket itself, which is a different
	// resource from any object and not one this store hands out.
	if _, err := store.PresignDownload(context.Background(), testBucket, "", time.Minute); err == nil {
		t.Fatal("PresignDownload with an empty key returned no error")
	}
}

func TestPresignDownloadFallsBackToTheConfiguredTTL(t *testing.T) {
	store := newTestStore(t, testEndpoint) // 15 minute default

	tests := []struct {
		name string
		ttl  time.Duration
	}{
		{"zero", 0},
		{"negative", -time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			downloadURL, err := store.PresignDownload(context.Background(), testBucket, testKey, tt.ttl)
			if err != nil {
				t.Fatalf("PresignDownload: %v", err)
			}
			// Without the fallback the URL is signed for no time at all — it is
			// already expired when the client receives it.
			if !strings.Contains(downloadURL, "X-Amz-Expires=900") {
				t.Fatalf("URL %q does not carry the configured 15 minute TTL", downloadURL)
			}
		})
	}
}

func TestPresignDownloadReportsASigningFailure(t *testing.T) {
	store := newStoreWithoutCredentials(t)

	_, err := store.PresignDownload(context.Background(), testBucket, testKey, 5*time.Minute)
	if err == nil {
		t.Fatal("PresignDownload without credentials returned no error")
	}
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a signing failure was reported as a missing object")
	}
}

func TestStatRejectsAnEmptyKey(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	// A HEAD for the bucket rather than an object answers 200 with a length that
	// has nothing to do with any photo.
	if _, err := store.Stat(context.Background(), testBucket, ""); err == nil {
		t.Fatal("Stat with an empty key returned no error")
	}
}

func TestStatWithoutAContentLength(t *testing.T) {
	// S3-compatible stores and proxies answer a HEAD without a length. A zero
	// would read as an empty object and fail the size check for the wrong reason,
	// so the store has to say it does not know.
	store := newStoreWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			t.Errorf("Stat sent %s, want HEAD", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	})

	_, err := store.Stat(context.Background(), testBucket, testKey)
	if err == nil {
		t.Fatal("Stat of a response with no Content-Length returned no error")
	}
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a response with no Content-Length was reported as a missing object")
	}
}

func TestReadPrefixRejectsBadArguments(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("0123456789abcdef")))

	tests := []struct {
		name string
		key  string
		n    int
	}{
		{"empty key", "", 12},
		{"no bytes", testKey, 0},
		{"negative count", testKey, -1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := store.ReadPrefix(context.Background(), testBucket, tt.key, tt.n)
			if err == nil {
				t.Fatalf("ReadPrefix(%q, %d) returned no error", tt.key, tt.n)
			}
			// Where the refusal came from is half of what is being asserted here,
			// and for the empty key it is the half that can fail. The SDK refuses
			// an empty key as well, one step later and in its own words — "input
			// member Key must not be empty" — so the wire is silent whichever guard
			// this store has, and an assertion about traffic alone proves nothing
			// about the guard. A store that leaned on that would be leaving the
			// shape of its own contract to a dependency's serialisation checks.
			var sdkErr *smithy.OperationError
			if errors.As(err, &sdkErr) {
				t.Fatalf("ReadPrefix(%q, %d) was refused by the SDK rather than by the store: %v", tt.key, tt.n, err)
			}
		})
	}

	// Asking for nothing is only worth it if it costs nothing: a guard that fell
	// through would have ranged the store for the whole photo. This is what holds
	// the n <= 0 arms — each of them would arrive as a request, and either arm on
	// its own is enough to fail here. The empty key has no such arm to hold, which
	// is why its refusal is asserted above instead.
	if got := server.lastRange(); got != "" {
		t.Fatalf("a rejected read ranged the store with %q", got)
	}
}

func TestReadPrefixReportsATruncatedBody(t *testing.T) {
	// The sniff is only as good as the bytes that arrived. A body cut off mid-read
	// has to fail rather than hand the format check a short prefix, which reads as
	// a corrupt image and rejects a photo that is fine.
	store := newStoreWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-11/20")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("0123"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		panic(http.ErrAbortHandler)
	})

	prefix, err := store.ReadPrefix(context.Background(), testBucket, testKey, 12)
	if err == nil {
		t.Fatalf("ReadPrefix of a truncated body returned %d bytes and no error", len(prefix))
	}
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a truncated body was reported as a missing object")
	}
}

func TestReadPrefixTreatsEvery404AsAMissingObject(t *testing.T) {
	// B2, LocalStack and a proxy in front of either answer 404 with different
	// bodies — none, a modelled NoSuchKey, a NoSuchBucket that says nothing about
	// the key at all. All of them mean the photo is gone, and a caller that
	// treated an unrecognised body as a store failure would stall a cleanup.
	tests := []struct {
		name string
		body string
	}{
		{"bare", ""},
		{"modelled key error", s3ErrorBody("NoSuchKey")},
		{"unmapped code", s3ErrorBody("NoSuchBucket")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newStoreWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.body != "" {
					w.Header().Set("Content-Type", "application/xml")
				}
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, tt.body)
			})

			if _, err := store.ReadPrefix(context.Background(), testBucket, testKey, 12); !errors.Is(err, ErrObjectNotFound) {
				t.Fatalf("ReadPrefix against a 404 (%s) error = %v, want ErrObjectNotFound", tt.name, err)
			}
		})
	}
}

func TestIsNotFoundRecognisesWhatAStoreCallsAGoneObject(t *testing.T) {
	// The codes are the contract with the store: NoSuchKey from S3 and B2,
	// NotFound from the proxies that sit in front, 404 from a status-only answer.
	// Anything else is a real failure and must stay one.
	tests := []struct {
		code string
		want bool
	}{
		{"NoSuchKey", true},
		{"NotFound", true},
		{"404", true},
		{"AccessDenied", false},
		{"InternalError", false},
	}

	for _, tt := range tests {
		t.Run(tt.code, func(t *testing.T) {
			err := &smithy.GenericAPIError{Code: tt.code, Message: tt.code}
			if got := isNotFound(err); got != tt.want {
				t.Fatalf("isNotFound(%s) = %v, want %v", tt.code, got, tt.want)
			}
		})
	}
}

func TestOperationsReportAStoreFailureWithItsCause(t *testing.T) {
	// The endpoint takes the request and hangs up without answering — a store
	// behind a proxy that restarts mid-call, a connection killed between the two.
	// Every operation has to hand the transport's failure back rather than a bare
	// "storage failed": an operator cannot tell a store that went away from a
	// missing key otherwise.
	store := newStoreWithDroppedConnection(t)

	tests := []struct {
		name string
		call func(*Store) error
	}{
		{"stat", func(s *Store) error {
			_, err := s.Stat(context.Background(), testBucket, testKey)
			return err
		}},
		{"read prefix", func(s *Store) error {
			_, err := s.ReadPrefix(context.Background(), testBucket, testKey, 12)
			return err
		}},
		{"delete", func(s *Store) error {
			return s.Delete(context.Background(), testBucket, testKey)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call(store)
			if err == nil {
				t.Fatal("the operation returned no error against an endpoint that hung up")
			}
			if errors.Is(err, ErrObjectNotFound) {
				t.Fatal("a connection failure was reported as a missing object")
			}
			// The cause is named rather than merely absent: the transport's own
			// report of a peer that hung up has to come out the far side of the
			// wrapping, which is what an operator reads the error for.
			if !errors.Is(err, io.EOF) {
				t.Fatalf("error = %v, want the transport's cause to survive the wrapping", err)
			}
		})
	}
}

func TestDeleteRejectsAnEmptyBucket(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	// The bucket arrives with the job rather than with the key, so an empty one is
	// a wiring bug: without the guard this signs a DELETE for wherever an empty
	// bucket name resolves to.
	if err := store.Delete(context.Background(), "", testKey); err == nil {
		t.Fatal("Delete with an empty bucket returned no error")
	}
	if got := server.deletedKeys(); len(got) != 0 {
		t.Fatalf("a rejected delete removed %v", got)
	}
}

func TestDeleteReportsAStoreFailure(t *testing.T) {
	noRetries(t)
	store := newStoreWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	err := store.Delete(context.Background(), testBucket, testKey)
	if err == nil {
		t.Fatal("Delete against a store answering 500 returned no error")
	}
	// A 500 that reads as "already gone" is the worst outcome: cleanup would
	// report success and leave the photo in the bucket.
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a 500 was reported as a missing object")
	}
}

func TestDeleteManyRejectsAnEmptyBucket(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	if err := store.DeleteMany(context.Background(), "", []string{testKey}); err == nil {
		t.Fatal("DeleteMany with an empty bucket returned no error")
	}
	if got := server.deletedKeys(); len(got) != 0 {
		t.Fatalf("a rejected batch removed %v", got)
	}
}

func TestDeleteManySplitsAtTheStoreBatchLimit(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	// One key over S3's own ceiling, which is where a batch that is not paginated
	// loses the tail — and an event's last photo is as real as its first.
	keys := make([]string, 0, deleteBatch+1)
	for i := range deleteBatch + 1 {
		keys = append(keys, fmt.Sprintf("events/evt-1/photo-%d.jpg", i))
	}

	if err := store.DeleteMany(context.Background(), testBucket, keys); err != nil {
		t.Fatalf("DeleteMany: %v", err)
	}

	if got, want := server.batchSizes(), []int{deleteBatch, 1}; !slices.Equal(got, want) {
		t.Fatalf("batches = %v, want %v", got, want)
	}
	if got := len(server.deletedKeys()); got != deleteBatch+1 {
		t.Fatalf("deleted %d keys, want %d", got, deleteBatch+1)
	}
}

func TestDeleteManyReportsAStoreFailure(t *testing.T) {
	noRetries(t)
	store := newStoreWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	err := store.DeleteMany(context.Background(), testBucket, []string{testKey})
	if err == nil {
		t.Fatal("DeleteMany against a store answering 500 returned no error")
	}
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a 500 was reported as a missing object")
	}
}

func TestDeleteManyReportsPerKeyFailures(t *testing.T) {
	// The batch call answers 200 even when it refused some of the keys, so the
	// error list is the only signal there is. Ignoring it makes a cleanup report
	// success while the photos stay in the bucket.
	store := newStoreWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `<DeleteResult><Error><Key>`+testKey+
			`</Key><Code>AccessDenied</Code><Message>Access Denied</Message></Error></DeleteResult>`)
	})

	err := store.DeleteMany(context.Background(), testBucket, []string{testKey})
	if err == nil {
		t.Fatal("DeleteMany of a batch the store refused returned no error")
	}
	if errors.Is(err, ErrObjectNotFound) {
		t.Fatal("a per-key failure was reported as a missing object")
	}
	if !strings.Contains(err.Error(), "Access Denied") {
		t.Fatalf("error = %v, want the store's own message for the failed key", err)
	}
}

// newStoreWithHandler points a store at a server that answers to whatever the
// test needs — the shape a real store only produces when something is wrong.
func newStoreWithHandler(t *testing.T, handler http.HandlerFunc) *Store {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return newTestStore(t, server.URL)
}

// newStoreWithDroppedConnection builds a store whose endpoint reads the request
// and then hangs up without answering, which is a failure that is neither a 404
// nor an error this package raised.
//
// The endpoint stays bound for the whole test rather than being an address that
// was listening a moment ago. A port that has been released belongs to whoever
// takes it next — another test binary on the same machine is enough — and the
// operation under test would then fail some other way and be reported as this
// package's bug. A listener nothing can take makes the failure the same on every
// run.
//
// Aborting the handler is how a live server produces that failure on demand: it
// stops the connection before a status line is written, so what the caller gets
// from the transport is a hangup rather than a response to interpret.
func newStoreWithDroppedConnection(t *testing.T) *Store {
	t.Helper()

	noRetries(t)
	return newStoreWithHandler(t, func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	})
}

// newStoreWithoutCredentials clears every provider in the SDK's default chain
// before building a store that has none of its own. The chain is what a real
// instance-role deployment uses, and a developer's own keys would otherwise
// decide whether these tests fail.
func newStoreWithoutCredentials(t *testing.T) *Store {
	t.Helper()
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "")
	t.Setenv("AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "absent"))
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "absent"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	store, err := New(context.Background(), Settings{
		Region:       testRegion,
		Endpoint:     testEndpoint,
		UploadURLTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return store
}

// noRetries keeps the SDK from re-sending to a fake that fails on purpose.
// Retrying is the SDK's own business, and three attempts with backoff add
// seconds to a suite that is only asserting this package's wrapping.
func noRetries(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
}

func s3ErrorBody(code string) string {
	return `<?xml version="1.0" encoding="UTF-8"?><Error><Code>` + code + `</Code><Message>` + code + `</Message></Error>`
}
