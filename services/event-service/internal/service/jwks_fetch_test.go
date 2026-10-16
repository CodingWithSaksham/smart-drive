package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The tests here drive fetchJWKS against a real HTTP server. Every arm is a
// refusal: the endpoint is named by configuration, there is no second one to
// fall back to, and the cached set is left exactly as it was when a fetch
// fails — so what these assert is that each refusal is reported rather than
// silently turning into an empty key set.

func TestFetchJWKSRefusesAnEndpointItCannotRequest(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		want     string
	}{
		{
			// A URL that is missing its scheme, which is what a half-filled
			// setting looks like. Nothing can be dialed, so the request is never
			// built and the error comes from the URL parser.
			name:     "endpoint is not a URL",
			endpoint: "://auth-service:8081/jwks",
			want:     "missing protocol scheme",
		},
		{
			// A compose service name pasted in without the scheme. http.NewRequest
			// accepts this — the scheme is a valid token and the rest parses as an
			// opaque part — so the refusal comes from the transport instead. The two
			// cases are separate arms for that reason: fixing the first by adding a
			// scheme is what produces the second.
			name:     "endpoint carries a scheme net/http cannot speak",
			endpoint: "auth-service:8081/jwks",
			want:     "unsupported protocol scheme",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := fetchJWKS(context.Background(), test.endpoint, time.Second); err == nil {
				t.Fatalf("fetchJWKS(%q) = nil, want an error", test.endpoint)
			} else if !strings.Contains(err.Error(), test.want) {
				t.Errorf("fetchJWKS(%q) error = %v, want it to mention %q", test.endpoint, err, test.want)
			}
		})
	}
}

func TestFetchJWKSRefusesAResponseItCannotUse(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantErr  string
		wantKeys int
	}{
		{
			// Anything but 200. A reverse proxy's error page and a redirect are
			// both this arm, and a key set read out of one would be worse than
			// none at all.
			name:    "status is not 200",
			status:  http.StatusServiceUnavailable,
			body:    `{"keys":[]}`,
			wantErr: "unexpected status 503 Service Unavailable",
		},
		{
			name:    "body is not JSON",
			status:  http.StatusOK,
			body:    `<html>sign in to continue</html>`,
			wantErr: "decode JWKS",
		},
		{
			// An empty set is a document, not a fetch failure: fetchJWKS reports
			// what the endpoint said, and Refresh is what refuses to cache nothing.
			name:     "an empty key set is still a document",
			status:   http.StatusOK,
			body:     `{"keys":[]}`,
			wantKeys: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(server.Close)

			document, err := fetchJWKS(context.Background(), server.URL, time.Second)
			if test.wantErr != "" {
				if err == nil {
					t.Fatal("fetchJWKS() = nil, want an error")
				}
				if !strings.Contains(err.Error(), test.wantErr) {
					t.Errorf("error = %v, want it to mention %q", err, test.wantErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("fetchJWKS() error = %v, want nil", err)
			}
			if len(document.Keys) != test.wantKeys {
				t.Errorf("fetched %d keys, want %d", len(document.Keys), test.wantKeys)
			}
		})
	}
}

func TestFetchJWKSRefusesToFollowARedirect(t *testing.T) {
	var reached int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&reached, 1)
		_, _ = io.WriteString(w, `{"keys":[]}`)
	}))
	t.Cleanup(destination.Close)

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	t.Cleanup(redirect.Close)

	_, err := fetchJWKS(context.Background(), redirect.URL, time.Second)
	if err == nil {
		t.Fatal("fetchJWKS() = nil, want an error")
	}
	if !strings.Contains(err.Error(), "unexpected status 302") {
		t.Errorf("error = %v, want the redirect reported as its own status", err)
	}

	// The request count is the assertion, not the error: a client that follows a
	// redirect gets a 200 and a body from wherever it was sent, and this one does
	// not. Configuration named the endpoint, so a redirect can only move the
	// trust anchor somewhere it was never pointed at.
	if got := atomic.LoadInt32(&reached); got != 0 {
		t.Errorf("the redirect target received %d requests, want 0", got)
	}
}

func TestFetchJWKSCapsTheBodyItWillRead(t *testing.T) {
	document := func(t *testing.T, kidLength int) string {
		t.Helper()

		key := validJWK()
		key.Kid = strings.Repeat("k", kidLength)
		encoded, err := json.Marshal(jwksDocument{Keys: []JWK{key}})
		if err != nil {
			t.Fatalf("marshal the JWKS document: %v", err)
		}
		return string(encoded)
	}

	tests := []struct {
		name      string
		kidLength int
		// A limit that truncated the read leaves the decoder mid-value, which json
		// reports as an unexpected EOF — so the case below fails for the cap's
		// reason and not because the body happened to be malformed.
		wantErr error
	}{
		{
			// The control. Same shape, a few kilobytes shorter, and it decodes. A
			// valid document followed by padding would prove nothing: the decoder
			// stops at the first complete value and never reads the padding at all,
			// so only a value that cannot be completed inside the cap can fail
			// because of it.
			name:      "a document that fits under the cap decodes",
			kidLength: maxJWKSBytes - 4096,
		},
		{
			name:      "a document that runs past the cap is truncated",
			kidLength: maxJWKSBytes,
			wantErr:   io.ErrUnexpectedEOF,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body := document(t, test.kidLength)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, body)
			}))
			t.Cleanup(server.Close)

			fetched, err := fetchJWKS(context.Background(), server.URL, time.Second)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("fetchJWKS() error = %v, want %v", err, test.wantErr)
				}
				return
			}

			if err != nil {
				t.Fatalf("fetchJWKS() error = %v, want nil", err)
			}
			// The count is checked on its own so that an empty result reports
			// itself instead of panicking on the key that is not there.
			if len(fetched.Keys) != 1 {
				t.Fatalf("fetched %d keys, want the 1 the document carried", len(fetched.Keys))
			}
			if got := len(fetched.Keys[0].Kid); got != test.kidLength {
				t.Errorf("the fetched kid is %d bytes, want the %d the document carried", got, test.kidLength)
			}
		})
	}
}

func TestDecodeBase64URL(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		want    []byte
		wantErr bool
	}{
		{
			name:  "unpadded url-safe encoding",
			value: "aGk",
			want:  []byte("hi"),
		},
		{
			// The only input that reaches the padded fallback, and the reason it
			// exists: the raw decoder refuses '=' outright, because padding is only
			// legal with WithPadding, and a peer that pads anyway is not a reason
			// to refuse a well-formed key.
			name:  "padded url-safe encoding falls back to the padded decoder",
			value: "aGk=",
			want:  []byte("hi"),
		},
		{
			// The padded arm's alphabet, which the cases around it do not pin: this
			// value needs the padding *and* is spelled in the URL alphabet, so the
			// characters '-_' stand for bytes "+/" would not — the two alphabets
			// disagree about what it decodes to rather than only about the padding.
			// "aGk=" above cannot tell them apart, because "hi" has no character on
			// either side of the two spellings; the standard-alphabet case below
			// only pins the refusal, so a fallback that refused the standard
			// alphabet and then failed to read this one would pass everything else
			// in this table.
			name:  "padded url-safe encoding in the alphabet the standard one spells differently",
			value: "-_8=",
			want:  []byte{0xfb, 0xff},
		},
		{
			// The standard alphabet is refused by both arms. A body that decodes
			// under a different alphabet is a body from a different protocol.
			name:    "standard base64 alphabet",
			value:   "+/ab",
			wantErr: true,
		},
		{
			name:    "neither arm decodes",
			value:   "aGk!!",
			wantErr: true,
		},
		{
			// The raw decoder accepts "" and reports no error, which is why
			// validateKey cannot lean on this to refuse an empty modulus: n="" goes
			// through here as an empty modulus and is only caught by the bit-length
			// check on the other side.
			name:  "empty value decodes to an empty modulus",
			value: "",
			want:  nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			decoded, err := decodeBase64URL(test.value)
			if test.wantErr {
				if err == nil {
					t.Fatalf("decodeBase64URL(%q) = %q, want an error", test.value, decoded)
				}
				return
			}

			if err != nil {
				t.Fatalf("decodeBase64URL(%q) error = %v, want nil", test.value, err)
			}
			if !bytes.Equal(decoded, test.want) {
				t.Errorf("decodeBase64URL(%q) = %q, want %q", test.value, decoded, test.want)
			}
		})
	}
}
