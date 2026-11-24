package handlers_test

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

var (
	coverDigest = sha256.Sum256([]byte("cover"))
	coverHash   = base64.StdEncoding.EncodeToString(coverDigest[:])
	coverBody   = fmt.Sprintf(`{"size_bytes": 2048, "sha256": %q}`, coverHash)
)

func coverFixture(t *testing.T) (*eventsFixture, uuid.UUID) {
	t.Helper()

	fixture := newEventsFixture(t, callerID.String())
	eventID := uuid.New()
	fixture.events.Event = &models.Event{ID: eventID, Name: "Convocation"}
	return fixture, eventID
}

// pendingCover seeds an upload whose link is still valid.
func pendingCover(fixture *eventsFixture, eventID uuid.UUID) (uuid.UUID, string) {
	uploadID := uuid.New()
	key := objectkey.Cover(eventID, uploadID)
	fixture.events.PutCoverObject(models.CoverObject{
		ID: uploadID, EventID: eventID, Bucket: testutil.EventsSettings().Bucket, ObjectKey: key,
		DeleteAfter: time.Now().Add(time.Hour),
	})
	return uploadID, key
}

func completeBody(uploadID uuid.UUID) string {
	return fmt.Sprintf(`{"upload_id": %q}`, uploadID)
}

func TestRequestCoverAnswersWithAnUploadIDAndAPresignedPut(t *testing.T) {
	fixture, eventID := coverFixture(t)

	response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover", coverBody)
	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	var body struct {
		UploadID uuid.UUID                   `json:"upload_id"`
		Upload   *interfaces.PresignedUpload `json:"upload"`
	}
	decodeResponse(t, response, &body)

	if body.Upload == nil {
		t.Fatal("the response carries no upload")
	}
	if body.UploadID == uuid.Nil {
		t.Fatal("the response carries no upload_id")
	}
	if body.Upload.Method != http.MethodPut {
		t.Errorf("method = %q, want PUT", body.Upload.Method)
	}
	if !strings.HasSuffix(body.Upload.URL, "/"+objectkey.Cover(eventID, body.UploadID)) {
		t.Errorf("url = %q, want the key derived from the upload id", body.Upload.URL)
	}
	if body.Upload.Headers["Content-Length"] != "2048" {
		t.Errorf("headers = %v, want the signed length", body.Upload.Headers)
	}
	if !reflect.DeepEqual(fixture.blobs.PresignedChecksums, []string{coverHash}) {
		t.Errorf("signed checksums = %q, want the declared hash", fixture.blobs.PresignedChecksums)
	}
}

func TestRequestCoverRefusesABadBody(t *testing.T) {
	sized := func(size any) string { return fmt.Sprintf(`{"size_bytes": %v, "sha256": %q}`, size, coverHash) }
	hashed := func(hash string) string { return fmt.Sprintf(`{"size_bytes": 2048, "sha256": %q}`, hash) }

	for name, body := range map[string]string{
		"no body":          "",
		"not JSON":         "not json",
		"no size":          fmt.Sprintf(`{"sha256": %q}`, coverHash),
		"a size of zero":   sized(0),
		"a negative size":  sized(-1),
		"a size as text":   sized(`"2048"`),
		"over the maximum": sized(testutil.EventsSettings().MaxUploadBytes + 1),
		"no hash":          `{"size_bytes": 2048}`,
		"an empty hash":    hashed(""),
		"a short hash":     hashed(coverHash[:40]),
		"an unpadded hash": hashed(strings.TrimRight(coverHash, "=")),
		"a hash as hex":    hashed(fmt.Sprintf("%x", coverDigest)),
	} {
		t.Run(name, func(t *testing.T) {
			fixture, eventID := coverFixture(t)

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover", body)

			if response.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("status = %d, want 400", response.StatusCode)
			}
			refusal := errorBody(t, response)
			if refusal.Error != "invalid_cover" {
				t.Errorf("error code = %q, want invalid_cover", refusal.Error)
			}
			if !strings.Contains(refusal.Message, "size_bytes") || !strings.Contains(refusal.Message, "sha256") || strings.Contains(refusal.Message, "upload_id") {
				t.Errorf("message = %q, want only the fields this route takes", refusal.Message)
			}
			if len(fixture.blobs.PresignedSizes) != 0 {
				t.Errorf("signed %v for a refused body", fixture.blobs.PresignedSizes)
			}
		})
	}
}

func TestCompleteCoverRefusesABadUploadID(t *testing.T) {
	for name, body := range map[string]string{
		"no body":         "",
		"not JSON":        "not json",
		"no upload id":    `{}`,
		"an empty id":     `{"upload_id": ""}`,
		"a malformed id":  `{"upload_id": "not-a-uuid"}`,
		"the nil uuid":    fmt.Sprintf(`{"upload_id": %q}`, uuid.Nil),
		"an id as number": `{"upload_id": 7}`,
	} {
		t.Run(name, func(t *testing.T) {
			fixture, eventID := coverFixture(t)

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover/complete", body)

			if response.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("status = %d, want 400", response.StatusCode)
			}
			refusal := errorBody(t, response)
			if refusal.Error != "invalid_cover" {
				t.Errorf("error code = %q, want invalid_cover", refusal.Error)
			}
			if !strings.Contains(refusal.Message, "upload_id") || strings.Contains(refusal.Message, "size_bytes") {
				t.Errorf("message = %q, want only the fields this route takes", refusal.Message)
			}
			if fixture.blobs.StatCalls != 0 {
				t.Error("a refused body reached storage")
			}
		})
	}
}

func TestCoverRoutesAnswerNotFoundForAnUnknownEvent(t *testing.T) {
	for name, route := range map[string]struct{ path, body string }{
		"request":  {"/cover", coverBody},
		"complete": {"/cover/complete", completeBody(uuid.New())},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, _ := coverFixture(t)

			response := send(t, fixture.app, http.MethodPost, "/events/"+uuid.New().String()+route.path, route.body)

			if response.StatusCode != fiber.StatusNotFound {
				t.Fatalf("status = %d, want 404", response.StatusCode)
			}
			if code := errorBody(t, response).Error; code != "event_not_found" {
				t.Errorf("error code = %q, want event_not_found", code)
			}
		})
	}
}

func TestCoverRoutesRefuseAMalformedEventID(t *testing.T) {
	// Each body is valid, so only the event id can be what is refused.
	for path, body := range map[string]string{
		"/events/not-a-uuid/cover":          coverBody,
		"/events/not-a-uuid/cover/complete": completeBody(uuid.New()),
	} {
		t.Run(path, func(t *testing.T) {
			fixture, _ := coverFixture(t)

			response := send(t, fixture.app, http.MethodPost, path, body)

			if response.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("status = %d, want 400", response.StatusCode)
			}
			if code := errorBody(t, response).Error; code != "validation_error" {
				t.Errorf("error code = %q, want validation_error", code)
			}
		})
	}
}

func TestCoverRoutesAreAdministratorsOnly(t *testing.T) {
	for name, route := range map[string]struct{ path, body string }{
		"request":  {"/cover", coverBody},
		"complete": {"/cover/complete", completeBody(uuid.New())},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newUserEventsFixture(t, strangerID.String())
			eventID := uuid.New()
			fixture.events.Event = &models.Event{ID: eventID}

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+route.path, route.body)

			if response.StatusCode != fiber.StatusForbidden {
				t.Fatalf("status = %d, want 403", response.StatusCode)
			}
			_ = response.Body.Close()
			if len(fixture.blobs.PresignedSizes) != 0 || fixture.blobs.StatCalls != 0 || len(fixture.events.Promotions) != 0 {
				t.Error("a refused caller reached the service")
			}
		})
	}
}

func TestCompleteCoverAnswersWithTheEvent(t *testing.T) {
	fixture, eventID := coverFixture(t)
	uploadID, key := pendingCover(fixture, eventID)

	response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover/complete", completeBody(uploadID))
	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	var body map[string]any
	decodeResponse(t, response, &body)

	if body["id"] != eventID.String() {
		t.Errorf("id = %v, want %s", body["id"], eventID)
	}
	if want := "https://storage.test/download/" + key; body["cover_url"] != want {
		t.Errorf("cover_url = %v, want %s", body["cover_url"], want)
	}
	for _, hidden := range []string{"cover_bucket", "cover_key", "CoverBucket", "CoverKey"} {
		if _, present := body[hidden]; present {
			t.Errorf("the response exposes %s", hidden)
		}
	}
}

func TestCompleteCoverRejectionShape(t *testing.T) {
	tests := []struct {
		name   string
		spoil  func(*testutil.FakeBlobs)
		reason string
	}{
		{"nothing uploaded", func(b *testutil.FakeBlobs) { b.StatErr = interfaces.ErrObjectNotFound }, "not_uploaded"},
		{"too large", func(b *testutil.FakeBlobs) { b.StatSize = testutil.EventsSettings().MaxUploadBytes + 1 }, "too_large"},
		{"not an image", func(b *testutil.FakeBlobs) { b.Prefix = zipSignature }, "unsupported_format"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture, eventID := coverFixture(t)
			uploadID, _ := pendingCover(fixture, eventID)
			test.spoil(fixture.blobs)

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover/complete", completeBody(uploadID))
			if response.StatusCode != fiber.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422", response.StatusCode)
			}

			var body map[string]any
			decodeResponse(t, response, &body)

			want := map[string]any{"error": "upload_rejected", "message": test.reason}
			if !reflect.DeepEqual(body, want) {
				t.Errorf("body = %v, want %v", body, want)
			}
		})
	}
}

func TestCompleteCoverOfAnUnknownUploadIsNotUploaded(t *testing.T) {
	fixture, eventID := coverFixture(t)

	response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover/complete", completeBody(uuid.New()))
	if response.StatusCode != fiber.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", response.StatusCode)
	}

	var body map[string]any
	decodeResponse(t, response, &body)
	if want := (map[string]any{"error": "upload_rejected", "message": "not_uploaded"}); !reflect.DeepEqual(body, want) {
		t.Errorf("body = %v, want %v", body, want)
	}
}

func TestReadsCarryCoverURLOnlyForAnEventWithACover(t *testing.T) {
	fixture, eventID := coverFixture(t)
	key := objectkey.Cover(eventID, uuid.New())
	fixture.events.Event.CoverBucket = "cover-bucket"
	fixture.events.Event.CoverKey = key
	bare := models.Event{ID: uuid.New(), Name: "No cover"}
	fixture.events.Listed = []models.Event{*fixture.events.Event, bare}
	fixture.events.Total = 2
	want := "https://storage.test/download/" + key

	var one map[string]any
	decodeResponse(t, send(t, fixture.app, http.MethodGet, "/events/"+eventID.String(), ""), &one)
	if one["cover_url"] != want {
		t.Errorf("GET one: cover_url = %v, want %s", one["cover_url"], want)
	}

	var list struct {
		Events []map[string]any `json:"events"`
	}
	decodeResponse(t, send(t, fixture.app, http.MethodGet, "/events/", ""), &list)
	if len(list.Events) != 2 {
		t.Fatalf("listed %d events, want 2", len(list.Events))
	}
	if list.Events[0]["cover_url"] != want {
		t.Errorf("GET list: cover_url = %v, want %s", list.Events[0]["cover_url"], want)
	}
	if _, present := list.Events[1]["cover_url"]; present {
		t.Errorf("an event without a cover carries cover_url = %v", list.Events[1]["cover_url"])
	}
}
