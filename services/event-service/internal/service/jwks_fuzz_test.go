package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// FuzzParseRSAPublicKey drives the JWK reader over arbitrary bytes.
//
// This is the one place the service parses a cryptographic key out of a document
// it fetched over the network, and it runs inside the refresh goroutine — the
// loop that keeps token verification working across a key rotation. A panic here
// does not fail a request: it either kills the process or, if it merely ended
// the goroutine, freezes the key set until every token signed with a rotated key
// is refused, with nothing in the logs saying why.
//
// The table tests beside this file pin the refusals someone thought of — a
// modulus that is not base64, an exponent outside the accepted range, a key type
// that is not RSA. Fuzzing is for the shapes nobody enumerated.
func FuzzParseRSAPublicKey(f *testing.F) {
	// A real key, serialised the way the peer publishes it, so the seed corpus
	// starts from something the decoder is expected to accept.
	if encoded, err := json.Marshal(validJWK()); err == nil {
		f.Add(string(encoded))
	}

	// Degenerate shapes, because the mutator reaches these fastest anyway and
	// they document the boundaries the reader is expected to hold.
	f.Add("")
	f.Add("{}")
	f.Add("null")
	f.Add("[]")
	f.Add(`{"kty":"RSA"}`)
	f.Add(`{"kty":"RSA","n":"!!!","e":"AQAB"}`)
	f.Add(`{"kty":"EC","n":"AQAB","e":"AQAB"}`)

	f.Fuzz(func(t *testing.T, encoded string) {
		key, err := parseRSAPublicKey(encoded)
		if err != nil {
			return
		}
		// Accepting without producing a key would be worse than refusing: the
		// caller hands this straight to the verifier, and a nil key there is a
		// nil dereference rather than a 401.
		if key == nil {
			t.Fatalf("parseRSAPublicKey(%q) accepted the input and returned no key", encoded)
		}
	})
}

// FuzzDecodeBase64URL drives the decoder every JWK field goes through.
//
// It is small enough to look obviously correct, which is exactly why it is worth
// fuzzing: it has two arms — raw URL encoding and a padded fallback — and the
// fallback is reached only by input that makes the first arm fail. The property
// asserted below is that the two agree with each other: the same bytes have to
// decode to the same value whichever of their two spellings arrives, so a key
// cannot be cached under two different fingerprints because a peer padded its
// base64.
//
// It has to be stated over both spellings. Re-encoding a decode with
// RawURLEncoding cannot produce padding, so a target that decodes only that
// string reads it back through the arm that just produced it and never reaches
// the fallback at all: it passes on every input the mutator can build, including
// one handled by a decoder whose fallback has been deleted. The padded spelling
// is the only one that reaches the fallback, and it is the one that makes a
// broken fallback a failing input rather than a silent arm nothing executes.
func FuzzDecodeBase64URL(f *testing.F) {
	// The padded spelling is the only input that reaches the fallback arm, and
	// the raw spelling the only one that does not.
	f.Add("aGk")
	f.Add("aGk=")
	f.Add("")
	f.Add("+/ab") // standard, not URL, alphabet: neither arm can read it
	f.Add("aGk!!")

	f.Fuzz(func(t *testing.T, value string) {
		decoded, err := decodeBase64URL(value)
		if err != nil {
			return
		}

		// Both spellings of the bytes it accepted have to decode back to them.
		// The raw one carries no padding, so the first arm reads it; the padded
		// one carries padding the first arm refuses, so it has nowhere to go but
		// the fallback. Each arm is therefore the other's witness: the padded
		// spelling fails the moment the fallback stops decoding, and the raw
		// spelling fails the moment the first arm stops decoding what it, or a
		// peer, spelled without padding.
		for _, spelling := range []string{
			base64.RawURLEncoding.EncodeToString(decoded),
			base64.URLEncoding.EncodeToString(decoded),
		} {
			again, err := decodeBase64URL(spelling)
			if err != nil {
				t.Fatalf("decodeBase64URL(%q) = %d bytes, but the same bytes spelled %q were refused: %v", value, len(decoded), spelling, err)
			}
			if !bytes.Equal(again, decoded) {
				t.Errorf("decodeBase64URL is not stable: %q and %q decoded to different bytes", value, spelling)
			}
		}
	})
}
