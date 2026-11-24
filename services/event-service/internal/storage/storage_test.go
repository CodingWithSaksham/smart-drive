package storage

import (
	"context"
	"encoding/xml"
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
	batches  []int // keys per DeleteObjects request, to see how DeleteMany splits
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

	// The batch delete addresses the bucket rather than an object — POST
	// /{bucket}?delete with an XML body — so it is handled before the key is cut
	// out of the path, which such a request does not have.
	if r.Method == http.MethodPost && strings.TrimSuffix(r.URL.Path, "/") == "/"+testBucket {
		f.serveBatchDelete(w, r)
		return
	}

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
			// end < start is the range an unguarded ReadPrefix sends —
			// "bytes=0--1" for n = 0, "bytes=0--2" for n = -1, whose parsed
			// last byte is negative — so the slice below is out of bounds on
			// exactly the input the guard's own test exists to refuse. A real
			// store answers a range it cannot satisfy with 416; panicking here
			// instead reaches the caller as a transport failure (the SDK
			// retries the aborted connection three times), which reads as a
			// broken endpoint rather than as the range that was refused.
			if err != nil || end < start || start > len(body) {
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

// serveBatchDelete answers DeleteObjects, whose request and response are both
// XML — a different shape from the single-object DELETE the switch handles.
func (f *fakeS3) serveBatchDelete(w http.ResponseWriter, r *http.Request) {
	if _, ok := r.URL.Query()["delete"]; !ok {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	var request struct {
		Objects []struct {
			Key string `xml:"Key"`
		} `xml:"Object"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&request); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	type deleted struct {
		Key string `xml:"Key"`
	}
	result := struct {
		XMLName xml.Name  `xml:"DeleteResult"`
		Deleted []deleted `xml:"Deleted"`
	}{}
	f.batches = append(f.batches, len(request.Objects))
	for _, object := range request.Objects {
		f.deleted = append(f.deleted, object.Key)
		// A key that is not there is still a success: that is what makes a
		// retried cleanup safe.
		delete(f.objects, object.Key)
		result.Deleted = append(result.Deleted, deleted{Key: object.Key})
	}

	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_ = xml.NewEncoder(w).Encode(result)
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

func (f *fakeS3) batchSizes() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.batches...)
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
		AccessKeyID:     "test-access-key",
		SecretAccessKey: "test-secret-key",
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

func TestPresignUploadReturnsAPutWithASignedLength(t *testing.T) {
	store := newTestStore(t, testEndpoint)
	const contentLength = int64(5 << 20)

	upload, err := store.PresignUpload(context.Background(), testBucket, testKey, contentLength, "")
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

func TestPresignUsesThePublicEndpointWhenSet(t *testing.T) {
	const publicEndpoint = "http://localhost:4566"

	for _, tc := range []struct {
		name, public, wantPrefix string
	}{
		{"public endpoint set", publicEndpoint, publicEndpoint + "/"},
		{"public endpoint empty", "", testEndpoint + "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := New(context.Background(), Settings{
				Endpoint:       testEndpoint,
				PublicEndpoint: tc.public,
				Region:         testRegion,
				AccessKeyID:    "test-access-key", SecretAccessKey: "test-secret-key",
				UploadURLTTL:   15 * time.Minute,
				MaxUploadBytes: 10 << 20,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			upload, err := store.PresignUpload(context.Background(), testBucket, testKey, 1024, "")
			if err != nil {
				t.Fatalf("PresignUpload: %v", err)
			}
			if !strings.HasPrefix(upload.URL, tc.wantPrefix) {
				t.Errorf("upload URL = %q, want prefix %q", upload.URL, tc.wantPrefix)
			}

			download, err := store.PresignDownload(context.Background(), testBucket, testKey, time.Minute)
			if err != nil {
				t.Fatalf("PresignDownload: %v", err)
			}
			if !strings.HasPrefix(download, tc.wantPrefix) {
				t.Errorf("download URL = %q, want prefix %q", download, tc.wantPrefix)
			}
		})
	}
}

func TestPresignUploadRefusesALengthAboveTheLimit(t *testing.T) {
	store := newTestStore(t, testEndpoint)

	// The store is configured for 10 MiB; nothing larger may be signed, because
	// a signed length is the only thing stopping it from being stored.
	if _, err := store.PresignUpload(context.Background(), testBucket, testKey, 10<<20+1, ""); err == nil {
		t.Fatal("PresignUpload above the configured limit returned no error")
	}
}

func TestPresignUploadRejectsBadArguments(t *testing.T) {
	store := &Store{uploadURLTTL: time.Minute}

	if _, err := store.PresignUpload(context.Background(), testBucket, "", 1024, ""); err == nil {
		t.Fatal("PresignUpload with an empty key returned no error")
	}
	if _, err := store.PresignUpload(context.Background(), testBucket, testKey, 0, ""); err == nil {
		t.Fatal("PresignUpload with a zero length returned no error")
	}
	if _, err := store.PresignUpload(context.Background(), testBucket, testKey, -1, ""); err == nil {
		t.Fatal("PresignUpload with a negative length returned no error")
	}
}

func TestPresignDownload(t *testing.T) {
	store := newTestStore(t, testEndpoint)

	url, err := store.PresignDownload(context.Background(), testBucket, testKey, 5*time.Minute)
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

	size, err := store.Stat(context.Background(), testBucket, testKey)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if size != int64(len(body)) {
		t.Fatalf("Stat = %d, want %d", size, len(body))
	}
}

func TestStatNotFound(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	_, err := store.Stat(context.Background(), testBucket, "events/evt-1/missing.jpg")
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("Stat of a missing object error = %v, want ErrObjectNotFound", err)
	}
}

func TestReadPrefixSendsRangeAndReturnsPrefix(t *testing.T) {
	// A PNG signature followed by real IHDR bytes.
	body := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D, 'I', 'H', 'D', 'R', 0x00, 0x00, 0x01, 0x00}
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, body))

	prefix, err := store.ReadPrefix(context.Background(), testBucket, testKey, 12)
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

	prefix, err := store.ReadPrefix(context.Background(), testBucket, testKey, 12)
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

	_, err := store.ReadPrefix(context.Background(), testBucket, "events/evt-1/missing.jpg", 12)
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("ReadPrefix of a missing object error = %v, want ErrObjectNotFound", err)
	}
}

func TestSHA256HashesTheWholeObject(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("abc")))

	got, err := store.SHA256(context.Background(), testBucket, testKey)
	if err != nil {
		t.Fatalf("SHA256: %v", err)
	}

	if want := "ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0="; got != want {
		t.Fatalf("SHA256 = %q, want %q", got, want)
	}
	// The whole object, not a prefix: a ranged read would hash the head and
	// accept any tail.
	if got := server.lastRange(); got != "" {
		t.Fatalf("SHA256 sent Range %q, want a full read", got)
	}
}

func TestSHA256NotFound(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	_, err := store.SHA256(context.Background(), testBucket, "events/evt-1/missing.jpg")
	if !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("SHA256 of a missing object error = %v, want ErrObjectNotFound", err)
	}
}

func TestSHA256RejectsAnEmptyKey(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	if _, err := store.SHA256(context.Background(), testBucket, ""); err == nil {
		t.Fatal("SHA256 with no key succeeded")
	}
}

func TestDelete(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	if err := store.Delete(context.Background(), testBucket, testKey); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	deleted := server.deletedKeys()
	if len(deleted) != 1 || deleted[0] != testKey {
		t.Fatalf("deleted keys = %v, want [%s]", deleted, testKey)
	}
}

func TestDeleteEmptyKey(t *testing.T) {
	store, _ := newStoreWithServer(t, nil)

	if err := store.Delete(context.Background(), testBucket, ""); err == nil {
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

func TestDeleteMany(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	// One key that exists and one that does not. The second is not an error:
	// the store answers success for a key it does not hold, which is what makes
	// a retried cleanup safe rather than something to special-case.
	absent := "events/nobody/absent.jpg"
	if err := store.DeleteMany(context.Background(), testBucket, []string{testKey, absent}); err != nil {
		t.Fatalf("DeleteMany: %v", err)
	}

	deleted := server.deletedKeys()
	if len(deleted) != 2 {
		t.Fatalf("deleted %v, want both keys", deleted)
	}
	found := map[string]bool{}
	for _, key := range deleted {
		found[key] = true
	}
	if !found[testKey] || !found[absent] {
		t.Errorf("deleted %v, want %q and %q", deleted, testKey, absent)
	}
}

func TestDeleteManyOfNothing(t *testing.T) {
	store, server := newStoreWithServer(t, fakeS3Objects(testKey, []byte("junk")))

	// No keys is no request: an event with no photos must not spend one.
	if err := store.DeleteMany(context.Background(), testBucket, nil); err != nil {
		t.Errorf("DeleteMany(nil) = %v, want nil", err)
	}
	if got := server.deletedKeys(); len(got) != 0 {
		t.Errorf("an empty batch deleted %v", got)
	}
}

func fakeS3Objects(key string, body []byte) map[string][]byte {
	return map[string][]byte{key: body}
}
