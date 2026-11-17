package smoke_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// A real PNG, encoded rather than hand-written, because the confirmation path
// sniffs the STORED BYTES: a fabricated signature would be refused by the format
// gate, and a test asserting the happy path would fail for the right reason but
// the wrong test.
func testPNG(t *testing.T) []byte {
	t.Helper()

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	img.Set(0, 0, color.RGBA{R: 0x20, G: 0x40, B: 0x80, A: 0xff})

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode a PNG: %v", err)
	}
	return buf.Bytes()
}

type uploadBatch struct {
	BatchID uuid.UUID `json:"batch_id"`
	EventID uuid.UUID `json:"event_id"`
	Uploads []struct {
		PhotoID   uuid.UUID `json:"photo_id"`
		ObjectKey string    `json:"object_key"`
		Upload    struct {
			URL     string            `json:"url"`
			Method  string            `json:"method"`
			Headers map[string]string `json:"headers"`
		} `json:"upload"`
	} `json:"uploads"`
}

func decodeInto[T any](t *testing.T, resp *http.Response, wantStatus int) T {
	t.Helper()

	var out T
	if resp.StatusCode != wantStatus {
		var body bytes.Buffer
		_, _ = body.ReadFrom(resp.Body)
		t.Fatalf("status = %d, want %d: %s", resp.StatusCode, wantStatus, body.String())
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("the body is not the JSON this route documents: %v", err)
	}
	return out
}

// TestAPhotoTravelsTheWholeWay is the end-to-end path a client walks, over real
// infrastructure: the event is created in Postgres, the upload is signed by the
// object store, the bytes land in LocalStack, the confirmation reads them back,
// and the job is published to a real queue.
//
// Every one of those steps has a unit test over a fake. What none of them has is
// the seam between two of them — the signature the storage service produces
// being one the object store accepts, or the key this service looks up being the
// one an upload actually wrote. Those are the failures this tier exists for, and
// they are exactly the ones a double cannot produce.
func TestAPhotoTravelsTheWholeWay(t *testing.T) {
	// The stack first, so that a host with none of it up skips on the variable
	// that says so rather than on one of the two below.
	s := startStack(t)

	// This tier is the one that puts bytes through the object store and a job
	// through the queue, so it is the one that needs both pointed somewhere real.
	requireLocalStack(t)

	// Before the first authenticated request, because the service's key set
	// loads in the background and app.New deliberately does not wait for it. A
	// request that lands first is answered 503 — errNoKeysCached, because the
	// miss path declines to refetch inside the floor the initial sync just
	// stamped — and the first assertion below would then fail on a service doing
	// exactly what it was built to do. Readiness is false until the key set is
	// cached, which is what makes it the thing to wait on — and what it reports
	// is this run's set, because the boot caches under a key of this run's own
	// (stack_test.go) rather than the one every previous run left behind.
	s.waitReady(t)

	png := testPNG(t)

	// 1. An event, owned by the caller.
	//
	// The name is unique per run because event names are unique per owner and
	// this suite runs against the stack's own database, shared with every other
	// run of it. A fixed name collides with whatever a run that failed partway
	// left behind, and the failure it produces — 409 on the first request —
	// points at the name rather than at whatever actually broke.
	created := s.do(t, s.asAdmin(t, http.MethodPost, "/v1/", smokeUser,
		fmt.Sprintf(`{"name":%q}`, fmt.Sprintf("smoke event %s", uuid.New()))))
	event := decodeInto[struct {
		ID uuid.UUID `json:"id"`
	}](t, created, fiber.StatusCreated)

	if event.ID == uuid.Nil {
		t.Fatal("the event was created with no id")
	}

	// 2. One presigned upload, declaring the exact size of what will be sent —
	// the length is signed into the URL, so a mismatch is refused by the object
	// store rather than by this service.
	digest := sha256.Sum256(png)
	body := fmt.Sprintf(`{"photos":[{"size_bytes":%d,"sha256":%q}]}`, len(png), base64.StdEncoding.EncodeToString(digest[:]))
	requested := s.do(t, s.asAdmin(t, http.MethodPost, fmt.Sprintf("/v1/%s/uploads", event.ID), smokeUser, body))
	batch := decodeInto[uploadBatch](t, requested, fiber.StatusCreated)

	if len(batch.Uploads) != 1 {
		t.Fatalf("asked for one upload, got %d", len(batch.Uploads))
	}
	target := batch.Uploads[0]

	// 3. The bytes go straight to storage, with the method and headers the
	// signature covers. This is the step that proves the signature is real: the
	// object store verifies it, and nothing in this process is asked.
	put, err := http.NewRequest(target.Upload.Method, target.Upload.URL, bytes.NewReader(png))
	if err != nil {
		t.Fatalf("build the upload request: %v", err)
	}
	for name, value := range target.Upload.Headers {
		put.Header.Set(name, value)
	}

	stored, err := http.DefaultClient.Do(put)
	if err != nil {
		t.Fatalf("upload to the object store: %v", err)
	}
	t.Cleanup(func() { _ = stored.Body.Close() })

	if stored.StatusCode/100 != 2 {
		var detail bytes.Buffer
		_, _ = detail.ReadFrom(stored.Body)
		t.Fatalf("the object store refused a signed upload: %d %s", stored.StatusCode, detail.String())
	}

	// 4. Confirmation, which reads the object back: size by HEAD, format by a
	// ranged GET of the magic bytes.
	completed := s.do(t, s.asAdmin(t, http.MethodPost,
		fmt.Sprintf("/v1/%s/photos/%s/complete", event.ID, target.PhotoID), smokeUser, ""))
	decodeInto[map[string]any](t, completed, fiber.StatusOK)

	// 5. And it is listed, which is what a client polls to show progress.
	listed := s.do(t, s.asAdmin(t, http.MethodGet, fmt.Sprintf("/v1/%s/photos", event.ID), smokeUser, ""))
	photos := decodeInto[struct {
		Photos []struct {
			ID        uuid.UUID `json:"id"`
			Status    string    `json:"status"`
			ObjectKey string    `json:"object_key"`
			URL       string    `json:"url"`
		} `json:"photos"`
		Total int64 `json:"total"`
	}](t, listed, fiber.StatusOK)

	if photos.Total != 1 || len(photos.Photos) != 1 {
		t.Fatalf("the event lists %d photos (total %d), want 1", len(photos.Photos), photos.Total)
	}

	photo := photos.Photos[0]
	if photo.ID != target.PhotoID {
		t.Errorf("listed photo %s, want the one that was uploaded, %s", photo.ID, target.PhotoID)
	}
	if photo.ObjectKey != target.ObjectKey {
		t.Errorf("listed object key %q, want %q", photo.ObjectKey, target.ObjectKey)
	}
	// The status is past `pending`, which is what says the confirmation landed.
	// It is not asserted to be a single value: the results consumer may already
	// have moved it on, and pinning it would make this test's outcome depend on
	// how fast the peer is.
	if photo.Status == "pending" {
		t.Errorf("the photo is still pending after its upload was confirmed")
	}
	// A URL is what the browser is handed; without one the photo is listed and
	// unviewable.
	if photo.URL == "" {
		t.Error("the listed photo carries no download URL")
	}

	// 6. Now the same rows, read as somebody else.
	//
	// This is the only place the privacy rule meets real data. Everything above
	// asserts it against fakes that record the filter they were handed rather
	// than applying it — which is honest, because a fake with no face rows cannot
	// apply it — so a service that scoped the page and not the total, or scoped
	// the wrong query, would satisfy every one of those and still hand an
	// ordinary user this photo. Here the photo exists, the caller does not appear
	// in it, and the answer has to be nothing.
	//
	// Both routes answer the same way, and the sameness is the property rather
	// than a coincidence of how they are written.
	//
	// An empty 200 from the listing would read as the gentler answer — the caller
	// asked for photos and there are none they may see — and it would be a way to
	// ask a question about somebody else's work: 200-beside-empty against 404
	// tells a client which event ids are real. The 404 is what makes "an event
	// you do not appear in" and "an event that does not exist" one answer, so
	// there is nothing to learn from which one you got.
	for _, path := range []string{
		fmt.Sprintf("/v1/%s/photos", event.ID),
		fmt.Sprintf("/v1/%s", event.ID),
	} {
		resp := s.do(t, s.as(t, http.MethodGet, path, strangerUser, ""))
		if resp.StatusCode != fiber.StatusNotFound {
			t.Errorf("GET %s as an ordinary user who does not appear in the event = %d, want %d",
				path, resp.StatusCode, fiber.StatusNotFound)
		}
	}

	// 7. And the event goes away, cascading to the photo and its object. Two
	// reasons: this suite runs against the stack's own database rather than one
	// of its own, so it removes what it created rather than leaving it to
	// accumulate across runs; and the delete is the last write in the README's
	// table that the golden path would otherwise never touch.
	removed := s.do(t, s.asAdmin(t, http.MethodDelete, fmt.Sprintf("/v1/%s", event.ID), smokeUser, ""))
	if removed.StatusCode != fiber.StatusNoContent {
		t.Errorf("DELETE /v1/%s = %d, want %d", event.ID, removed.StatusCode, fiber.StatusNoContent)
	}
}
