package contract

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// FuzzDecodeResult drives the result decoder over arbitrary bytes.
//
// This is the one decoder in the service that reads something it did not write:
// the consumer hands it whatever arrived on the results queue, and it runs in a
// goroutine with no recover behind it. The table tests beside this file pin the
// shapes someone thought of — a missing field, a signed URL in a location, a
// non-finite distance. Fuzzing is for the shapes nobody thought of, and the
// failure it is looking for is the one that does not return at all.
//
// When it does return, the assertions below are the decoder's own promises
// rather than a restatement of one fixture: a refusal is always a bounded
// refusal from this package, and an acceptance is always internally consistent.
// A corpus that only checked "did not panic" would let through a body that was
// accepted with a job key belonging to some other photo, which is the failure
// that would actually matter — the result would be applied to the wrong row.
func FuzzDecodeResult(f *testing.F) {
	// Every result fixture, so the seed corpus starts from bodies the peer
	// genuinely sends rather than from shapes invented here.
	for _, name := range []string{
		"result_valid.json",
		"result_valid_no_matches.json",
		"result_valid_nobody_matched.json",
		"result_processing_status.json",
	} {
		body, err := os.ReadFile(filepath.Join(fixtureDir, name))
		if err != nil {
			f.Fatalf("read fixture %s: %v", name, err)
		}
		f.Add(body)
	}

	// A few degenerate seeds, because the mutator reaches these fastest anyway
	// and they document the boundaries the decoder is expected to hold.
	f.Add([]byte(``))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))

	f.Fuzz(func(t *testing.T, body []byte) {
		result, err := DecodeResult(body)

		if err != nil {
			// Every refusal this package makes is its own bounded type. Anything
			// else escaping would be a raw JSON or driver error reaching the
			// consumer, whose whole contract is that a refusal carries a code and
			// never the body.
			var refusal *Error
			if !errors.As(err, &refusal) {
				t.Fatalf("DecodeResult returned %T (%v), want a refusal from this package", err, err)
			}
			if !refusal.Permanent {
				t.Errorf("refusal %v is not permanent; every refusal this package makes is", refusal)
			}
			return
		}

		// Accepted. The decoder checked this key against these ids on the way in,
		// so it must still hold on the way out — and it is the property the
		// consumer's ledger is keyed on.
		if want := JobKey(result.EventID, result.PhotoID); result.JobKey != want {
			t.Fatalf("accepted job_key %q, want %q for the ids beside it", result.JobKey, want)
		}

		if result.Status != StatusCompleted && result.Status != StatusFailed {
			t.Errorf("accepted status %q, want %q or %q", result.Status, StatusCompleted, StatusFailed)
		}
		if result.FacesDetected < 0 {
			t.Errorf("accepted faces_detected %d, want a count, and a count cannot be negative", result.FacesDetected)
		}
	})
}
