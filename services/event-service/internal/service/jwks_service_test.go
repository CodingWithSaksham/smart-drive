package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
)

// This file is in package service rather than tests/unit so it can reach the
// unexported selectKey and validateKey. The middleware's tests use a fake key
// store, which means the one-key rule and the key-material bounds are only ever
// asserted here, against the code that actually runs.

func TestSelectKey(t *testing.T) {
	tests := []struct {
		name    string
		keys    map[string]string
		kid     string
		want    string
		wantErr bool
	}{
		{
			name: "token names a cached key",
			keys: map[string]string{"a": "key-a", "b": "key-b"},
			kid:  "b",
			want: "key-b",
		},
		{
			name:    "token names a key that is not cached",
			keys:    map[string]string{"a": "key-a"},
			kid:     "missing",
			wantErr: true,
		},
		{
			name: "token has no kid and exactly one key is cached",
			keys: map[string]string{"a": "key-a"},
			want: "key-a",
		},
		{
			// Two published keys make a kid-less token ambiguous. Guessing one
			// would verify against the wrong key half the time; refusing is the
			// only answer that cannot be wrong.
			name:    "token has no kid and two keys are cached",
			keys:    map[string]string{"a": "key-a", "b": "key-b"},
			wantErr: true,
		},
		{
			name:    "token has no kid and nothing is cached",
			keys:    map[string]string{},
			wantErr: true,
		},
		{
			name:    "token names a key while nothing is cached",
			keys:    map[string]string{},
			kid:     "a",
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := selectKey(test.keys, test.kid)

			if test.wantErr {
				if err == nil {
					t.Fatalf("selectKey() = %q, want an error", got)
				}
				// Every miss has to be ErrKeyNotFound: that sentinel is what
				// asks for a resync and what separates a 401 from a 503.
				if !errors.Is(err, interfaces.ErrKeyNotFound) {
					t.Errorf("error = %v, want it to wrap interfaces.ErrKeyNotFound", err)
				}
				return
			}

			if err != nil {
				t.Fatalf("selectKey() error = %v, want nil", err)
			}
			if got != test.want {
				t.Errorf("selectKey() = %q, want %q", got, test.want)
			}
		})
	}
}

// encodeModulus and encodeExponent render key material the way a JWKS document
// does: unsigned big-endian bytes, base64url without padding.
func encodeModulus(bits int) string {
	modulus := new(big.Int).Lsh(big.NewInt(1), uint(bits-1))
	modulus.Add(modulus, big.NewInt(1))
	return base64.RawURLEncoding.EncodeToString(modulus.Bytes())
}

func encodeExponent(value int64) string {
	return base64.RawURLEncoding.EncodeToString(big.NewInt(value).Bytes())
}

func validJWK() JWK {
	return JWK{
		Kty: "RSA",
		Use: "sig",
		Kid: "test-kid",
		Alg: "RS256",
		N:   encodeModulus(2048),
		E:   encodeExponent(65537),
	}
}

func TestValidateKeyAcceptsUsableKeys(t *testing.T) {
	if err := validateKey(validJWK()); err != nil {
		t.Fatalf("validateKey(valid) = %v, want nil", err)
	}
}

func TestValidateKeyRefusesUnusableKeys(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*JWK)
	}{
		{name: "key type is not RSA", mutate: func(k *JWK) { k.Kty = "EC" }},
		{name: "algorithm is not RS256", mutate: func(k *JWK) { k.Alg = "HS256" }},
		{name: "kid is empty", mutate: func(k *JWK) { k.Kid = "" }},
		{name: "modulus is empty", mutate: func(k *JWK) { k.N = "" }},
		{name: "exponent is empty", mutate: func(k *JWK) { k.E = "" }},
		{name: "modulus is not base64url", mutate: func(k *JWK) { k.N = "not base64!!" }},
		{name: "exponent is not base64url", mutate: func(k *JWK) { k.E = "not base64!!" }},
		{name: "modulus is below 2048 bits", mutate: func(k *JWK) { k.N = encodeModulus(1024) }},
		{name: "exponent is 1", mutate: func(k *JWK) { k.E = encodeExponent(1) }},
		{name: "exponent is 0", mutate: func(k *JWK) { k.E = encodeExponent(0) }},
		{
			// A hostile or broken document could carry an exponent far outside
			// what crypto/rsa accepts; refusing it here turns a permanent 401
			// storm into one skipped key.
			name:   "exponent exceeds the accepted range",
			mutate: func(k *JWK) { k.E = encodeExponent(1 << 40) },
		},
		{
			// Wider than int64. big.Int.Int64() is defined to return the low 64
			// bits, so this value's low bits ARE a valid exponent — a naive
			// bounds check reads it as 65537 and accepts a key whose real
			// exponent is different, which then fails every signature.
			name: "exponent is wider than int64 but its low bits are valid",
			mutate: func(k *JWK) {
				wide := new(big.Int).Lsh(big.NewInt(1), 80)
				wide.Add(wide, big.NewInt(65537))
				k.E = base64.RawURLEncoding.EncodeToString(wide.Bytes())
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key := validJWK()
			test.mutate(&key)

			if err := validateKey(key); err == nil {
				t.Fatal("validateKey() = nil, want an error")
			}
		})
	}
}

func TestParseRSAPublicKeyRoundTrips(t *testing.T) {
	key := validJWK()
	encoded, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}

	parsed, err := parseRSAPublicKey(string(encoded))
	if err != nil {
		t.Fatalf("parseRSAPublicKey() error = %v, want nil", err)
	}
	if bits := parsed.N.BitLen(); bits != 2048 {
		t.Errorf("modulus is %d bits, want 2048", bits)
	}
	if parsed.E != 65537 {
		t.Errorf("exponent = %d, want 65537", parsed.E)
	}
}

func TestParseRSAPublicKeyRefusesUnusableKeys(t *testing.T) {
	// A cached key that is unusable must be refused on read too: the cache is
	// written by sync, but nothing guarantees it was written by this version of
	// this service.
	key := validJWK()
	key.N = encodeModulus(512)
	encoded, err := json.Marshal(key)
	if err != nil {
		t.Fatalf("marshal JWK: %v", err)
	}

	if _, err := parseRSAPublicKey(string(encoded)); err == nil {
		t.Fatal("parseRSAPublicKey() = nil, want an error for a 512-bit modulus")
	}

	if _, err := parseRSAPublicKey("not json"); err == nil {
		t.Fatal("parseRSAPublicKey() = nil, want an error for a non-JSON body")
	}
}

func TestNewJWKSServiceGuardsNonPositiveInterval(t *testing.T) {
	// time.NewTicker panics on a non-positive duration, and Start calls it from
	// a goroutine — where a panic ends the process rather than one request.
	for _, interval := range []time.Duration{0, -time.Minute} {
		store := NewJWKSService(nil, "auth:jwks", "http://auth-service:8081/jwks", interval)
		if store.interval <= 0 {
			t.Errorf("interval = %v, want a positive default", store.interval)
		}
	}
}
