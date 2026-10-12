package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testBucket = "smartdrive-events"
	testKey    = "events/evt-1/photo-1.jpg"

	testRegion   = "us-east-1"
	testEndpoint = "http://127.0.0.1:9000" // never dialled by presigning
)

// fakeS3 is a tiny S3-shaped endpoint: enough of HEAD, ranged GET and DELETE
// to exercise the store without LocalStack.
type fakeS3 struct {
	mu       sync.Mutex
	objects  map[string][]byte
	ranges   []string
	deleted  []string
	headKeys []string
}

func newFakeS3(objects map[string][]byte) *fakeS3 {
	if objects == nil {
		objects = map[string][]byte{}
	}
	return &fakeS3{objects: objects}
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	key, ok := strings.CutPrefix(r.URL.Path, "/"+testBucket+"/")
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		f.deleted = append(f.deleted, key)
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)

	case http.MethodHead:
		f.headKeys = append(f.headKeys, key)
		body, found := f.objects[key]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		body, found := f.objects[key]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if rng := r.Header.Get("Range"); rng != "" {
			f.ranges = append(f.ranges, rng)
			start, end, err := parseRange(rng)
			if err != nil || start > len(body) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			if end >= len(body) {
				end = len(body) - 1
			}
			chunk := body[start : end+1]
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(chunk)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (f *fakeS3) lastRange() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.ranges) == 0 {
		return ""
	}
	return f.ranges[len(f.ranges)-1]
}

func (f *fakeS3) deletedKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func parseRange(header string) (int, int, error) {
	spec, ok := strings.CutPrefix(header, "bytes=")
	if !ok {
		return 0, 0, fmt.Errorf("bad range %q", header)
	}
	startStr, endStr, ok := strings.Cut(spec, "-")
	if !ok {
		return 0, 0, fmt.Errorf("bad range %q", header)
	}
	start, err := strconv.Atoi(startStr)
	if err != nil {
		return 0, 0, err
	}
	end, err := strconv.Atoi(endStr)
	if err != nil {
		return 0, 0, err
	}
	return start, end, nil
}

func newTestStore(t *testing.T, endpoint string) *Store {
	t.Helper()
	store, err := New(context.Background(), Settings{
		Endpoint:        endpoint,
		Region:          testRegion,
		Bucket:          testBucket,
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		AllowedBuckets:  []string{testBucket},
		UploadURLTTL:    15 * time.Minute,
		MaxUploadBytes:  10 << 20,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return store
}

func TestNewValidatesSettings(t *testing.T) {
	valid := Settings{
		Region:          testRegion,
		Bucket:          testBucket,
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
		UploadURLTTL:    time.Minute,
	}

	tests := []struct {
		name    string
		mutate  func(*Settings)
		wantErr bool
	}{
		{"valid", func(*Settings) {}, false},
		{"missing bucket", func(s *Settings) { s.Bucket = "" }, true},
		{"missing region", func(s *Settings) { s.Region = "" }, true},
		{"missing ttl", func(s *Settings) { s.UploadURLTTL = 0 }, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			settings := valid
			tt.mutate(&settings)
			if _, err := New(context.Background(), settings); (err != nil) != tt.wantErr {
				t.Fatalf("New() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestAllowedBucket(t *testing.T) {
	tests := []struct {
		name    string
		allowed []string
		bucket  string
		want    bool
	}{
		{"allowed", []string{"a", "b"}, "b", true},
		{"disallowed", []string{"a", "b"}, "c", false},
		{"empty allow-list denies everything", nil, "a", false},
		{"empty name never allowed", []string{"a"}, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &Store{allowedBuckets: tt.allowed}
			if got := store.AllowedBucket(tt.bucket); got != tt.want {
				t.Fatalf("AllowedBucket(%q) = %v, want %v", tt.bucket, got, tt.want)
			}
		})
	}
}

func TestPresignUploadReturnsAPutWithASignedLength(t *testing.T) {
	store := newTestStore(t, testEndpoint)
	const contentLength = int64(5 << 20)

	upload, err := store.PresignUpload(context.Background(), testKey, contentLength)
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}

	// PUT rather than POST: Backblaze B2 refuses browser uploads to a presigned
	// POST, and B2 is where this runs in production.
	if upload.Method != http.MethodPut {
		t.Fatalf("method = %q, want %q", upload.Method, http.MethodPut)
	}
	if !strings.HasPrefix(upload.URL, testEndpoint) {
		t.Fatalf("URL = %q, want it to point at the configured endpoint", upload.URL)
	}
	if !strings.Contains(upload.URL, testKey) {
		t.Fatalf("URL %q does not address %q", upload.URL, testKey)
	}

	parsed, err := url.Parse(upload.URL)
	if err != nil {
		t.Fatalf("URL %q does not parse: %v", upload.URL, err)
	}
	query := parsed.Query()
	if query.Get("X-Amz-Signature") == "" {
		t.Fatal("URL carries no X-Amz-Signature")
	}
	if got := query.Get("X-Amz-Expires"); got != "900" {
		t.Fatalf("X-Amz-Expires = %q, want 900 for the configured 15m", got)
	}

	// The signed length is the only bound enforced before the bytes land, so it
	// has to reach the client rather than stay inside the signature.
	want := strconv.FormatInt(contentLength, 10)
	if got := upload.Headers["Content-Length"]; got != want {
		t.Fatalf("Content-Length header = %q, want %q", got, want)
	}
}

func TestPresignUploadRefusesALengthAboveTheLimit(t *testing.T) {
	store := newTestStore(t, testEndpoint)

	// The store is configured for 10 MiB; nothing larger may be signed, because
	// a signed length is the only thing stopping it from being stored.
	if _, err := store.PresignUpload(context.Background(), testKey, 10<<20+1); err == nil {
		t.Fatal("PresignUpload above the configured limit returned no error")
	}
}

func TestPresignUploadRejectsBadArguments(t *testing.T) {
	store := &Store{bucket: testBucket, uploadURLTTL: time.Minute}

	if _, err := store.PresignUpload(context.Background(), "", 1024); err == nil {
		t.Fatal("PresignUpload with an empty key returned no error")
	}
	if _, err := store.PresignUpload(context.Background(), testKey, 0); err == nil {
		t.Fatal("PresignUpload with a zero length returned no error")
	}
	if _, err := store.PresignUpload(context.Background(), testKey, -1); err == nil {
		t.Fatal("PresignUpload with a negative length returned no error")
	}
}

func TestPresignDownload(t *testing.T) {
	store := newTestStore(t, testEndpoint)

	url, err := store.PresignDownload(context.Background(), testKey, 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignDownload: %v", err)
	}

	if !strings.Contains(url, testKey) {
		t.Fatalf("PresignDownload URL %q does not address %q", url, testKey)
	}
	if !strings.Contains(url, "X-Amz-Expires=300") {
		t.Fatalf("PresignDownload URL %q does not carry the requested 5 minute TTL", url)
	}
	if !strings.Contains(url, "X-Amz-Signature=") {
		t.Fatalf("PresignDownload URL %q is not signed", url)
	}
}

func TestStat(t *testing.T) {
	body := []byte("0123456789abcdef")
	store, _ := newStoreWithServer(t, fakeS3Objects(testKey, body))

	size, err := store.Stat(context.Background(), testKey)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if size != int64(len(body)) {
		t.Fatalf("Stat = %d, want %d", size, len(body))
	}
}

func TestStatNotFound(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	_, err := store.Stat(context.Background(), "events/evt-1/missing.jpg")
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Stat of a missing object error = %v, want ErrObjectNotFound", err)
	}
}

func TestReadPrefixSendsRangeAndReturnsPrefix(t *testing.T) {
	// A PNG signature followed by real IHDR bytes.
	body := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R', 0x00, 0x00, 0x01, 0x00}
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, body))

	prefix, err := store.ReadPrefix(context.Background(), testKey, 12)
	if err != nil {
		t.Fatalf("ReadPrefix: %v", err)
	}

	if got, want := server.lastRange(), "bytes=0-11"; got != want {
		t.Fatalf("Range header = %q, want %q", got, want)
	}
	if len(prefix) != 12 {
		t.Fatalf("ReadPrefix returned %d bytes, want 12", len(prefix))
	}
	if string(prefix) != string(body[:12]) {
		t.Fatalf("ReadPrefix returned %v, want %v", prefix, body[:12])
	}
}

func TestReadPrefixShorterThanRequested(t *testing.T) {
	body := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00}
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, body))

	prefix, err := store.ReadPrefix(context.Background(), testKey, 12)
	if err != nil {
		t.Fatalf("ReadPrefix of a short object: %v", err)
	}

	if server.lastRange() != "bytes=0-11" {
		t.Fatalf("Range header = %q, want bytes=0-11", server.lastRange())
	}
	if string(prefix) != string(body) {
		t.Fatalf("ReadPrefix returned %v, want the whole %d byte object", prefix, len(body))
	}
}

func TestReadPrefixNotFound(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	_, err := store.ReadPrefix(context.Background(), "events/evt-1/missing.jpg", 12)
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("ReadPrefix of a missing object error = %v, want ErrObjectNotFound", err)
	}
}

func TestDelete(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	if err := store.Delete(context.Background(), testKey); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	deleted := server.deletedKeys()
	if len(deleted) != 1 || deleted[0] != testKey {
		t.Fatalf("deleted keys = %v, want [%s]", deleted, testKey)
	}
}

func TestDeleteEmptyKey(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	if err := store.Delete(context.Background(), ""); err == nil {
		t.Fatal("Delete with an empty key returned no error")
	}
}

func newStoreWithServer(t *testing.T, objects map[string][]byte) (*Store, *fakeS3) {
	t.Helper()
	server := newFakeS3(objects)
	httpServer := httptest.NewServer(server)
	t.Cleanup(httpServer.Close)
	return newTestStore(t, httpServer.URL), server
}

func fakeS3Objects(key string, body []byte) map[string][]byte {
	return map[string][]byte{key: body}
}
