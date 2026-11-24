package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/url"
	"strings"
	"testing"
)

func checksumOf(content string) string {
	digest := sha256.Sum256([]byte(content))
	return base64.StdEncoding.EncodeToString(digest[:])
}

// signedQuery presigns against an endpoint that is never dialled and returns the
// URL's query, which is where SigV4 says what the signature covers.
func signedQuery(t *testing.T, checksum string) (url.Values, map[string]string) {
	t.Helper()

	upload, err := newTestStore(t, testEndpoint).PresignUpload(context.Background(), testBucket, testKey, 1024, checksum)
	if err != nil {
		t.Fatalf("PresignUpload: %v", err)
	}
	parsed, err := url.Parse(upload.URL)
	if err != nil {
		t.Fatalf("URL %q does not parse: %v", upload.URL, err)
	}
	return parsed.Query(), upload.Headers
}

// checksumParams are the query parameters that would carry a checksum outside
// the signature, where a store may ignore it.
func checksumParams(query url.Values) []string {
	var found []string
	for name := range query {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-checksum") || strings.HasPrefix(lower, "x-amz-sdk-checksum") {
			found = append(found, name)
		}
	}
	return found
}

func TestPresignUploadSignsTheChecksumAsAHeader(t *testing.T) {
	sum := checksumOf("the photo")

	query, headers := signedQuery(t, sum)

	// Exactly these: B2 accepted this set on 2026-11-18, and anything further is a
	// header a browser would have to replay.
	if got, want := query.Get("X-Amz-SignedHeaders"), "content-length;host;x-amz-checksum-sha256"; got != want {
		t.Errorf("X-Amz-SignedHeaders = %q, want %q", got, want)
	}
	if got := headers["X-Amz-Checksum-Sha256"]; got != sum {
		t.Errorf("X-Amz-Checksum-Sha256 header = %q, want %q; headers = %v", got, sum, headers)
	}
	if found := checksumParams(query); len(found) != 0 {
		t.Errorf("checksum carried in the query as %v, want only the signed header", found)
	}
}

func TestPresignUploadWithoutAChecksumSignsNone(t *testing.T) {
	query, headers := signedQuery(t, "")

	if got, want := query.Get("X-Amz-SignedHeaders"), "content-length;host"; got != want {
		t.Errorf("X-Amz-SignedHeaders = %q, want %q", got, want)
	}
	for name := range headers {
		if strings.Contains(strings.ToLower(name), "checksum") {
			t.Errorf("an upload with no checksum was handed header %q", name)
		}
	}
	if found := checksumParams(query); len(found) != 0 {
		t.Errorf("checksum carried in the query as %v", found)
	}
}

func TestPresignUploadRefusesAMalformedChecksum(t *testing.T) {
	good := checksumOf("the photo")

	for name, sum := range map[string]string{
		"not base64":          strings.Repeat("%", 44),
		"a 16 byte digest":    base64.StdEncoding.EncodeToString(make([]byte, 16)),
		"a 33 byte value":     base64.StdEncoding.EncodeToString(make([]byte, 33)),
		"unpadded":            strings.TrimRight(good, "="),
		"the URL alphabet":    base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, sha256.Size)),
		"non-canonical bits":  good[:42] + "B=",
		"a trailing newline":  good + "\n",
		"an embedded newline": good[:20] + "\n" + good[20:],
	} {
		t.Run(name, func(t *testing.T) {
			// No presigner: a value that reached the SDK would panic rather than pass.
			store := &Store{}
			if _, err := store.PresignUpload(context.Background(), testBucket, testKey, 1024, sum); err == nil {
				t.Fatalf("PresignUpload accepted the checksum %q", sum)
			}
		})
	}
}
