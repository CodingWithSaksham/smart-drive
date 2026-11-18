package handlers_test

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

func coverFixture(t *testing.T) (*eventsFixture, uuid.UUID) {
	t.Helper()

	fixture := newEventsFixture(t, callerID.String())
	eventID := uuid.New()
	fixture.events.Event = &models.Event{ID: eventID, Name: "Convocation"}
	return fixture, eventID
}

func TestRequestCoverAnswersWithAPresignedPut(t *testing.T) {
	fixture, eventID := coverFixture(t)

	response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover", `{"size_bytes": 2048}`)
	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	var body struct {
		Upload *interfaces.PresignedUpload `json:"upload"`
	}
	decodeResponse(t, response, &body)

	if body.Upload == nil {
		t.Fatal("the response carries no upload")
	}
	if body.Upload.Method != http.MethodPut {
		t.Errorf("method = %q, want PUT", body.Upload.Method)
	}
	if !strings.HasSuffix(body.Upload.URL, "/"+objectkey.CoverA(eventID)) {
		t.Errorf("url = %q, want the derived cover key", body.Upload.URL)
	}
	if body.Upload.Headers["Content-Length"] != "2048" {
		t.Errorf("headers = %v, want the signed length", body.Upload.Headers)
	}
}

func TestRequestCoverRefusesABadBody(t *testing.T) {
	overLimit := fmt.Sprintf(`{"size_bytes": %d}`, testutil.EventsSettings().MaxUploadBytes+1)

	for name, body := range map[string]string{
		"no body":          "",
		"not JSON":         "not json",
		"no size":          `{}`,
		"a size of zero":   `{"size_bytes": 0}`,
		"a negative size":  `{"size_bytes": -1}`,
		"a size as text":   `{"size_bytes": "2048"}`,
		"over the maximum": overLimit,
	} {
		t.Run(name, func(t *testing.T) {
			fixture, eventID := coverFixture(t)

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover", body)

			if response.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("status = %d, want 400", response.StatusCode)
			}
			if code := errorBody(t, response).Error; code != "invalid_cover" {
				t.Errorf("error code = %q, want invalid_cover", code)
			}
			if len(fixture.blobs.PresignedSizes) != 0 {
				t.Errorf("signed %v for a refused body", fixture.blobs.PresignedSizes)
			}
		})
	}
}

func TestCoverRoutesAnswerNotFoundForAnUnknownEvent(t *testing.T) {
	for name, route := range map[string]struct{ path, body string }{
		"request":  {"/cover", `{"size_bytes": 2048}`},
		"complete": {"/cover/complete", ""},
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
	for _, path := range []string{"/events/not-a-uuid/cover", "/events/not-a-uuid/cover/complete"} {
		t.Run(path, func(t *testing.T) {
			fixture, _ := coverFixture(t)

			response := send(t, fixture.app, http.MethodPost, path, `{"size_bytes": 2048}`)

			if response.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("status = %d, want 400", response.StatusCode)
			}
			_ = response.Body.Close()
		})
	}
}

func TestCoverRoutesAreAdministratorsOnly(t *testing.T) {
	for name, route := range map[string]struct{ path, body string }{
		"request":  {"/cover", `{"size_bytes": 2048}`},
		"complete": {"/cover/complete", ""},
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
			if len(fixture.blobs.PresignedSizes) != 0 || fixture.blobs.StatCalls != 0 || len(fixture.events.CoverWrites) != 0 {
				t.Error("a refused caller reached the service")
			}
		})
	}
}

func TestCompleteCoverAnswersWithTheEvent(t *testing.T) {
	fixture, eventID := coverFixture(t)

	response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover/complete", "")
	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}

	var body map[string]any
	decodeResponse(t, response, &body)

	if body["id"] != eventID.String() {
		t.Errorf("id = %v, want %s", body["id"], eventID)
	}
	if want := "https://storage.test/download/" + objectkey.CoverA(eventID); body["cover_url"] != want {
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
			test.spoil(fixture.blobs)

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/cover/complete", "")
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

func TestReadsCarryCoverURLOnlyForAnEventWithACover(t *testing.T) {
	fixture, eventID := coverFixture(t)
	fixture.events.Event.CoverBucket = "cover-bucket"
	fixture.events.Event.CoverKey = objectkey.CoverA(eventID)
	bare := models.Event{ID: uuid.New(), Name: "No cover"}
	fixture.events.Listed = []models.Event{*fixture.events.Event, bare}
	fixture.events.Total = 2
	want := "https://storage.test/download/" + objectkey.CoverA(eventID)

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
