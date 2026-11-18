package smoke_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/storage"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/google/uuid"
)

// TestTheStoreEnforcesASignedChecksum is what the rest of the checksum work rests
// on: /complete skips its download for a signed row because the store refused any
// other bytes. A fake cannot prove that, only the store itself can.
//
// It needs a store and a bucket and nothing else, so it does not boot the service.
func TestTheStoreEnforcesASignedChecksum(t *testing.T) {
	if absent := testutil.Missing("B2_ENDPOINT_URL", "B2_BUCKET"); absent != "" {
		t.Skipf("%s is not set — this puts real bytes through the object store", absent)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	bucket := os.Getenv("B2_BUCKET")
	store, err := storage.New(ctx, storage.Settings{
		Endpoint:        os.Getenv("B2_ENDPOINT_URL"),
		Region:          cmp.Or(os.Getenv("B2_REGION"), "us-east-1"),
		AccessKeyID:     os.Getenv("B2_ACCESS_KEY_ID"),
		SecretAccessKey: os.Getenv("B2_SECRET_ACCESS_KEY"),
		UploadURLTTL:    time.Minute,
		MaxUploadBytes:  1 << 20,
	})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}

	body := bytes.Repeat([]byte("smartdrive"), 1<<16) // about 655 KB
	digest := sha256.Sum256(body)
	checksum := base64.StdEncoding.EncodeToString(digest[:])

	// put sends sent to a link signed for body, the way a browser replays one.
	put := func(t *testing.T, key string, sent []byte) int {
		t.Helper()

		upload, err := store.PresignUpload(ctx, bucket, key, int64(len(body)), checksum)
		if err != nil {
			t.Fatalf("PresignUpload: %v", err)
		}
		request, err := http.NewRequestWithContext(ctx, upload.Method, upload.URL, bytes.NewReader(sent))
		if err != nil {
			t.Fatalf("build the upload: %v", err)
		}
		for name, value := range upload.Headers {
			request.Header.Set(name, value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatalf("upload: %v", err)
		}
		defer func() { _ = response.Body.Close() }()
		_, _ = io.Copy(io.Discard, response.Body)
		return response.StatusCode
	}

	t.Run("matching bytes are stored", func(t *testing.T) {
		key := "smoke/checksum/" + uuid.NewString()
		t.Cleanup(func() { _ = store.Delete(context.Background(), bucket, key) })

		if status := put(t, key, body); status != http.StatusOK {
			t.Fatalf("PUT of the signed bytes = %d, want 200", status)
		}
		size, err := store.Stat(ctx, bucket, key)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if size != int64(len(body)) {
			t.Errorf("stored %d bytes, want %d", size, len(body))
		}
	})

	t.Run("one flipped byte is refused and stores nothing", func(t *testing.T) {
		key := "smoke/checksum/" + uuid.NewString()
		t.Cleanup(func() { _ = store.Delete(context.Background(), bucket, key) })

		flipped := bytes.Clone(body)
		flipped[len(flipped)/2] ^= 0xff

		if status := put(t, key, flipped); status != http.StatusBadRequest {
			t.Fatalf("PUT of other bytes = %d, want 400", status)
		}
		if _, err := store.Stat(ctx, bucket, key); !errors.Is(err, storage.ErrObjectNotFound) {
			t.Errorf("Stat after a refused PUT = %v, want ErrObjectNotFound", err)
		}
	})
}
