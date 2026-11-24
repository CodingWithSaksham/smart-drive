package handlers_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The caller every test authenticates as, and one who owns nothing.
var (
	callerID   = uuid.MustParse("6f1c9d2e-5a4b-4c3d-8e2f-1b0a9c8d7e6f")
	strangerID = uuid.MustParse("9b8a7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d")
)

// eventsFixture wires the handler under test to its fakes, over the routes the
// service actually registers.
type eventsFixture struct {
	events  *testutil.FakeEvents
	photos  *testutil.FakePhotos
	faces   *testutil.FakeFaces
	results *testutil.FakeResults
	blobs   *testutil.FakeBlobs
	jobs    *testutil.FakeJobs
	app     *fiber.App
}

// newEventsFixture builds the app with userID as the authenticated caller, an
// administrator.
//
// Administrator is the default because most of these tests ask what a handler
// does rather than who may reach it, and the routes they drive are writes — a
// write is refused before the handler is entered unless the caller is an
// administrator, so an ordinary-user default would turn most of this file into
// tests of the guard. A test that wants the other role says so with
// newUserEventsFixture; the role boundary itself is proven in the middleware
// test and in the smoke tier, not here.
//
// An empty userID leaves the locals unset, which is what a route missing the JWT
// middleware would look like.
func newEventsFixture(t *testing.T, userID string) *eventsFixture {
	t.Helper()

	return newRoleEventsFixture(t, userID, true)
}

// newUserEventsFixture is the same app with an ordinary user as the caller: the
// one every write route refuses, and the one a read is scoped by.
func newUserEventsFixture(t *testing.T, userID string) *eventsFixture {
	t.Helper()

	return newRoleEventsFixture(t, userID, false)
}

func newRoleEventsFixture(t *testing.T, userID string, admin bool) *eventsFixture {
	t.Helper()

	events := &testutil.FakeEvents{}
	photos := &testutil.FakePhotos{}
	faces := &testutil.FakeFaces{}
	results := &testutil.FakeResults{}
	blobs := &testutil.FakeBlobs{Prefix: pngSignature}
	jobs := &testutil.FakeJobs{}
	eventService, err := service.NewEventService(events, photos, faces, results, blobs, jobs, testutil.EventsSettings())
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	handler := handlers.NewEventHandler(eventService)

	app := fiber.New()
	// A stand-in for middleware.JWT: it sets the same locals the real middleware
	// does, and nothing else.
	api := app.Group("/events", func(c fiber.Ctx) error {
		if userID != "" {
			c.Locals("user_id", userID)
			c.Locals("is_admin", admin)
		}
		return c.Next()
	})
	// The real guard, on the same seven routes the real router puts it on. Spelled
	// out rather than assumed, so a test that reaches a write has reached it the
	// way a request does — through the middleware, not around it.
	api.Post("/", middleware.RequireAdmin(), handler.Create)
	api.Get("/", handler.List)
	api.Get("/limits", middleware.RequireAdmin(), handler.Limits)
	api.Get("/:eventID", handler.Get)
	api.Delete("/:eventID", middleware.RequireAdmin(), handler.Delete)
	api.Post("/:eventID/uploads", middleware.RequireAdmin(), handler.RequestUploads)
	api.Post("/:eventID/cover", middleware.RequireAdmin(), handler.RequestCover)
	api.Post("/:eventID/cover/complete", middleware.RequireAdmin(), handler.CompleteCover)
	api.Post("/:eventID/photos/:photoID/complete", middleware.RequireAdmin(), handler.CompleteUpload)
	api.Get("/:eventID/photos", handler.ListPhotos)
	api.Get("/:eventID/photos/stale", middleware.RequireAdmin(), handler.StalePhotos)

	return &eventsFixture{events: events, photos: photos, faces: faces, results: results, blobs: blobs, jobs: jobs, app: app}
}

// The leading bytes of a real PNG, and of a zip archive wearing an image name.
var (
	pngSignature = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}
	zipSignature = []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00, 0x00, 0x00, 0x08, 0x00, 0x00, 0x00}
)

// send runs one request through the app and returns the response.
func send(t *testing.T, app *fiber.App, method, target, body string) *http.Response {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}

	request := httptest.NewRequest(method, target, reader)
	if body != "" {
		request.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	}

	response, err := app.Test(request, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return response
}

// decodeResponse reads the response body and closes it.
func decodeResponse(t *testing.T, response *http.Response, out any) {
	t.Helper()
	defer func() { _ = response.Body.Close() }()

	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		t.Fatalf("decode response body: %v", err)
	}
}

// errorBody reads the error a failed response carries, and closes the body.
func errorBody(t *testing.T, response *http.Response) models.ErrorResponse {
	t.Helper()

	var body models.ErrorResponse
	decodeResponse(t, response, &body)
	return body
}

func TestCreateEvent(t *testing.T) {
	tests := []struct {
		name       string
		userID     string
		body       string
		createErr  error
		wantStatus int
		wantCode   string
		wantName   string
	}{
		{
			name:       "an owner creates an event",
			userID:     callerID.String(),
			body:       `{"name":"  Convocation 2026  "}`,
			wantStatus: fiber.StatusCreated,
			wantName:   "Convocation 2026",
		},
		{
			name:       "a duplicate name conflicts",
			userID:     callerID.String(),
			body:       `{"name":"Convocation 2026"}`,
			createErr:  gorm.ErrDuplicatedKey,
			wantStatus: fiber.StatusConflict,
			wantCode:   "event_exists",
		},
		{
			name:       "an empty name is refused",
			userID:     callerID.String(),
			body:       `{"name":"   "}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "an over-long name is refused",
			userID:     callerID.String(),
			body:       fmt.Sprintf(`{"name":%q}`, strings.Repeat("a", 201)),
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a name with a path separator is refused",
			userID:     callerID.String(),
			body:       `{"name":"convocation/2026"}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a missing caller is unauthorized",
			body:       `{"name":"Convocation 2026"}`,
			wantStatus: fiber.StatusUnauthorized,
			wantCode:   "unauthorized",
		},
		{
			name:       "an unparseable caller is unauthorized",
			userID:     "not-a-uuid",
			body:       `{"name":"Convocation 2026"}`,
			wantStatus: fiber.StatusUnauthorized,
			wantCode:   "unauthorized",
		},
		{
			name:       "an unreadable body is refused",
			userID:     callerID.String(),
			body:       `{"name":`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, test.userID)
			fixture.events.CreateErr = test.createErr

			response := send(t, fixture.app, http.MethodPost, "/events/", test.body)

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if test.wantStatus != fiber.StatusCreated {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				// A request refused before the insert leaves nothing behind.
				// The conflict is the one refusal that gets as far as the
				// database — that is the whole point of asking it rather than
				// pre-checking — so it is not held to the same rule.
				if len(fixture.events.Created) != 0 && test.wantStatus != fiber.StatusConflict {
					t.Fatalf("a refused request still created %d events", len(fixture.events.Created))
				}
				return
			}

			var event models.Event
			decodeResponse(t, response, &event)

			if event.Name != test.wantName {
				t.Errorf("name = %q, want %q", event.Name, test.wantName)
			}
			// The owner comes from the token, not from the zero UUID a missing
			// local would leave behind: an event with no owner can never be
			// managed by anyone.
			if event.OwnerID != callerID {
				t.Errorf("owner = %s, want %s", event.OwnerID, callerID)
			}
			if event.ID == uuid.Nil {
				t.Error("the created event has no id")
			}
		})
	}
}

func TestRequestUploads(t *testing.T) {
	eventID := uuid.New()
	owner := callerID.String()

	tests := []struct {
		name string
		// asUser asks for the ordinary user's app rather than the
		// administrator's, which is the only difference the role makes to this
		// route: it decides whether the request reaches the handler at all.
		asUser      bool
		body        string
		wantStatus  int
		wantCode    string
		wantUploads int
		wantSizes   []int64
	}{
		{
			name:        "an administrator gets one presigned upload per declared size",
			body:        `{"photos":[{"size_bytes":1024,"sha256":"ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs="},{"size_bytes":524288,"sha256":"PiPoFgA5WUoziU9lZOGxNIu9egCI1CxKy3PurtWcAJ0="}]}`,
			wantStatus:  fiber.StatusCreated,
			wantUploads: 2,
			wantSizes:   []int64{1024, 524288},
		},
		{
			// The guard rather than the handler: an ordinary user is refused
			// before the service is asked anything, which is why this one is a
			// 403 and not the 404 a service-side refusal would have produced.
			name:       "an ordinary user cannot add photos",
			asUser:     true,
			body:       `{"photos":[{"size_bytes":1024,"sha256":"ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs="}]}`,
			wantStatus: fiber.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			name:       "an empty batch is refused",
			body:       `{"photos":[]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a body with no photos is refused",
			body:       `{}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a batch larger than the maximum is refused",
			body:       `{"photos":[{"size_bytes":1},{"size_bytes":2},{"size_bytes":3},{"size_bytes":4}]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a size above the maximum is refused",
			body:       `{"photos":[{"size_bytes":1048577}]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a size of zero is refused",
			body:       `{"photos":[{"size_bytes":0}]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			newFixture := newEventsFixture
			if test.asUser {
				newFixture = newUserEventsFixture
			}
			fixture := newFixture(t, owner)
			// The event exists, so each refusal below is the rule it names rather
			// than a not-found arriving first.
			fixture.events.Event = &models.Event{ID: eventID, OwnerID: callerID, Name: "Convocation"}

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/uploads", test.body)

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if test.wantStatus != fiber.StatusCreated {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				if len(fixture.photos.Batches) != 0 {
					t.Fatalf("a refused batch still created %d rows", len(fixture.photos.Batches))
				}
				return
			}

			var batch service.UploadBatch
			decodeResponse(t, response, &batch)

			if len(batch.Uploads) != test.wantUploads {
				t.Fatalf("uploads = %d, want %d", len(batch.Uploads), test.wantUploads)
			}
			if want := int(testutil.EventsSettings().UploadURLTTL.Seconds()); batch.ExpiresInSeconds != want {
				t.Errorf("expires_in_seconds = %d, want %d", batch.ExpiresInSeconds, want)
			}
			if batch.BatchID == uuid.Nil || batch.EventID != eventID {
				t.Errorf("batch id = %s, event id = %s, want a batch id and %s", batch.BatchID, batch.EventID, eventID)
			}

			// The size the client declared is the size signed into the URL: a
			// presigned PUT accepts exactly that many bytes, so anything else
			// makes every upload fail at the storage service.
			if !reflect.DeepEqual(fixture.blobs.PresignedSizes, test.wantSizes) {
				t.Errorf("presigned sizes = %v, want %v", fixture.blobs.PresignedSizes, test.wantSizes)
			}

			seen := map[uuid.UUID]bool{}
			for i, upload := range batch.Uploads {
				if upload.PhotoID == uuid.Nil || seen[upload.PhotoID] {
					t.Errorf("upload %d has a missing or repeated photo id %s", i, upload.PhotoID)
				}
				seen[upload.PhotoID] = true

				// events/<event_id>/<photo_id>.<ext> is a contract with the
				// face-recognition service, not an implementation detail.
				wantPrefix := fmt.Sprintf("events/%s/%s.", eventID, upload.PhotoID)
				if !strings.HasPrefix(upload.ObjectKey, wantPrefix) {
					t.Errorf("object key = %q, want prefix %q", upload.ObjectKey, wantPrefix)
				}
				if upload.Upload == nil || upload.Upload.URL == "" || upload.Upload.Method != http.MethodPut {
					t.Errorf("upload %d carries no presigned PUT: %+v", i, upload.Upload)
				}
			}

			if len(fixture.photos.Batches) != 1 {
				t.Fatalf("batches = %d, want the whole batch in one statement", len(fixture.photos.Batches))
			}
			for _, photo := range fixture.photos.Batches[0] {
				if photo.Status != models.PhotoStatusPending {
					t.Errorf("photo %s is %q, want pending", photo.ID, photo.Status)
				}
				if photo.Bucket != "test-bucket" {
					t.Errorf("photo %s is stored in %q", photo.ID, photo.Bucket)
				}
				if photo.EventID != eventID {
					t.Errorf("photo %s belongs to %s, want %s", photo.ID, photo.EventID, eventID)
				}
			}
		})
	}
}

// The hash is the client's claim about the bytes it is about to send, so it has
// to survive the trip from the body to the row the service writes.
func TestRequestUploadsCarriesTheHashToTheService(t *testing.T) {
	const hash = "ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs="
	eventID := uuid.New()
	fixture := newEventsFixture(t, callerID.String())
	fixture.events.Event = &models.Event{ID: eventID, OwnerID: callerID, Name: "Convocation"}

	response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/uploads",
		`{"photos":[{"size_bytes":1024,"sha256":"`+hash+`"}]}`)
	if response.StatusCode != fiber.StatusCreated {
		t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusCreated)
	}

	if len(fixture.photos.Batches) != 1 || fixture.photos.Batches[0][0].ContentSHA256 != hash {
		t.Fatalf("batches = %+v, want one row carrying %q", fixture.photos.Batches, hash)
	}
}

func TestRequestUploadsMapsDuplicatesAndConflicts(t *testing.T) {
	const hash = "ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs="
	eventID := uuid.New()
	body := `{"photos":[{"size_bytes":1024,"sha256":"` + hash + `"}]}`

	t.Run("a hash already stored is reported in place, not refused", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: callerID, Name: "Convocation"}
		existing := models.Photo{
			ID: uuid.New(), EventID: eventID, ContentSHA256: hash, Status: models.PhotoStatusCompleted,
		}
		fixture.photos.Photos = map[uuid.UUID]models.Photo{existing.ID: existing}

		response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/uploads", body)
		if response.StatusCode != fiber.StatusCreated {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusCreated)
		}

		var batch map[string]any
		decodeResponse(t, response, &batch)
		target := batch["uploads"].([]any)[0].(map[string]any)
		if target["photo_id"] != existing.ID.String() || target["duplicate"] != true || target["status"] != "completed" {
			t.Errorf("target = %v, want a completed duplicate of %s", target, existing.ID)
		}
		if _, present := target["upload"]; present {
			t.Errorf("a duplicate carries an upload: %v", target)
		}
	})

	t.Run("a racing insert is a 409 upload_conflict", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: callerID, Name: "Convocation"}
		fixture.photos.BatchErr = gorm.ErrDuplicatedKey

		response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/uploads", body)
		if response.StatusCode != fiber.StatusConflict {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusConflict)
		}
		if code := errorBody(t, response).Error; code != "upload_conflict" {
			t.Errorf("error code = %q, want upload_conflict", code)
		}
	})

	t.Run("a missing hash is a 400 that names sha256", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: callerID, Name: "Convocation"}

		response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/uploads",
			`{"photos":[{"size_bytes":1024}]}`)
		if response.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusBadRequest)
		}
		if message := errorBody(t, response).Message; !strings.Contains(message, "sha256") {
			t.Errorf("message = %q, want it to mention sha256", message)
		}
	})
}

func TestCompleteUpload(t *testing.T) {
	eventID := uuid.New()
	otherEventID := uuid.New()
	photoID := uuid.New()
	objectKey := fmt.Sprintf("events/%s/%s.jpg", eventID, photoID)
	owner := callerID.String()

	tests := []struct {
		name   string
		userID string
		// mayWrite is whether the caller is an administrator, which is the whole
		// of what the role decides on this route: the guard refuses an ordinary
		// user before the handler is entered, so the cases that set it false
		// expect a 403 and never reach the service at all.
		mayWrite bool
		// photo is the row this service already holds for the id being
		// confirmed, and every case names its status.
		//
		// The status is not optional. The column is `not null default 'pending'`
		// behind a CHECK over the five lifecycle states, so a photo left without
		// one is a row the database cannot store — and the writes on the
		// confirmation path are guarded on the state they find, so a fixture
		// that leaves it unset is asking the service to move a row that does not
		// exist. Every case here starts from `pending`, which is what a client
		// that has just been given upload URLs has, except the last, which is
		// explicit about the state it is testing.
		photo         *models.Photo
		statSize      int64
		statErr       error
		prefix        []byte
		prefixErr     error
		uploadErr     error
		publishErr    error
		thumbnailErr  error
		thumbnailSize int64
		deleteErr     error
		wantStatus    int
		wantCode      string
		wantReason    string
		wantDelete    bool
		// wantQueued is whether the photo should have reached `queued` — true
		// when a job was published, false when the publish failed and the photo
		// is left for the reconciler.
		wantQueued bool
		// wantThumbnailDropped is the one accepted upload that still removed
		// something: a thumbnail over the limit is deleted rather than recorded,
		// and the photo is queued without one.
		wantThumbnailDropped bool
	}{
		{
			name:       "an ordinary user cannot confirm an upload",
			userID:     strangerID.String(),
			mayWrite:   false,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     pngSignature,
			wantStatus: fiber.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			name:       "a photo of another event is not found",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: otherEventID, Bucket: "test-bucket", ObjectKey: fmt.Sprintf("events/%s/%s.jpg", otherEventID, photoID), Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     pngSignature,
			wantStatus: fiber.StatusNotFound,
			wantCode:   "photo_not_found",
		},
		{
			name:       "an oversized object is rejected and deleted",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1<<20 + 1,
			prefix:     pngSignature,
			wantStatus: fiber.StatusUnprocessableEntity,
			wantCode:   "upload_rejected",
			wantReason: "too_large",
			wantDelete: true,
		},
		{
			name:       "a zip wearing a .jpg name is rejected and deleted",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     zipSignature,
			wantStatus: fiber.StatusUnprocessableEntity,
			wantCode:   "upload_rejected",
			wantReason: "unsupported_format",
			wantDelete: true,
		},
		{
			name:       "a png is accepted",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     pngSignature,
			wantStatus: fiber.StatusOK,
			wantQueued: true,
		},
		{
			// The thumbnail is an object in the same bucket and passes the same
			// gate. One over the limit is dropped and the photo is queued anyway:
			// a thumbnail is optional, so losing it costs the grid view a
			// downscale rather than failing an upload whose original is fine.
			name:                 "an oversized thumbnail is dropped and the photo is still queued",
			userID:               owner,
			mayWrite:             true,
			photo:                &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:             1024,
			thumbnailSize:        1<<20 + 1,
			prefix:               pngSignature,
			wantStatus:           fiber.StatusOK,
			wantQueued:           true,
			wantThumbnailDropped: true,
		},
		{
			// Publishing failed, so the photo stays where the reconciler will
			// find it. Failing the confirmation instead would tell the client to
			// send bytes that are already stored, and reporting `queued` would
			// claim a job nothing enqueued.
			name:       "a publish failure leaves the photo uploaded",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     pngSignature,
			publishErr: errors.New("the queue is unreachable"),
			wantStatus: fiber.StatusOK,
			wantQueued: false,
		},
		{
			// The client confirmed an upload that never landed: it raced its own
			// PUT, or the PUT failed and it did not notice. Answering 500 would
			// say the server broke, when this is the client's to correct — and
			// correctable, because the photo stays pending and the same URL can
			// be retried.
			name:       "a confirmation for an object that is not there",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statErr:    interfaces.ErrObjectNotFound,
			prefix:     pngSignature,
			wantStatus: fiber.StatusUnprocessableEntity,
			wantCode:   "upload_rejected",
			wantReason: "not_uploaded",
		},
		{
			// The object is rejected and the cleanup cannot reach the bucket.
			// The upload is still refused: the object is left behind either way,
			// and failing the request would only turn a clear rejection into a
			// 500 the client can do nothing with.
			name:       "a rejection whose cleanup fails is still a rejection",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     zipSignature,
			deleteErr:  errors.New("storage is unreachable"),
			wantStatus: fiber.StatusUnprocessableEntity,
			wantCode:   "upload_rejected",
			wantReason: "unsupported_format",
			wantDelete: true,
		},
		{
			// A bucket that refuses the lookup is not an absent object. The
			// object being missing is the client's to correct; the store being
			// down is ours, and answering 422 would blame the wrong side.
			name:       "storage refuses the size lookup",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statErr:    errors.New("connection refused"),
			prefix:     pngSignature,
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			name:       "storage refuses the format read",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:   1024,
			prefix:     pngSignature,
			prefixErr:  errors.New("connection refused"),
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			// The object is there and is an image; only the thumbnail could not
			// be recorded. Nothing was deleted, and the photo is not marked:
			// the confirmation can simply be retried.
			name:         "the thumbnail cannot be recorded",
			userID:       owner,
			mayWrite:     true,
			photo:        &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusPending},
			statSize:     1024,
			prefix:       pngSignature,
			thumbnailErr: errors.New("connection refused"),
			wantStatus:   fiber.StatusInternalServerError,
			wantCode:     "internal_error",
		},
		{
			// A rejected upload is not a success to report, so the refusal stands
			// even when the move is retried.
			name:       "confirming a photo whose upload was rejected is a conflict",
			userID:     owner,
			mayWrite:   true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey, Status: models.PhotoStatusFailed},
			statSize:   1024,
			prefix:     pngSignature,
			uploadErr:  interfaces.ErrIllegalTransition,
			wantStatus: fiber.StatusConflict,
			wantCode:   "illegal_transition",
			wantReason: "the photo is not in a state that allows this",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			newFixture := newEventsFixture
			if !test.mayWrite {
				newFixture = newUserEventsFixture
			}
			fixture := newFixture(t, test.userID)
			fixture.photos.Photo = test.photo
			fixture.blobs.StatSize = test.statSize
			fixture.blobs.StatErr = test.statErr
			fixture.blobs.Prefix = test.prefix
			fixture.blobs.PrefixErr = test.prefixErr
			fixture.blobs.DeleteErr = test.deleteErr
			fixture.photos.ThumbnailErr = test.thumbnailErr
			if test.thumbnailSize > 0 {
				fixture.blobs.StatSizeOnCall = func(call int) (int64, bool) {
					if call == 1 {
						return test.statSize, true
					}
					return test.thumbnailSize, true
				}
			}
			fixture.photos.UploadErr = test.uploadErr
			fixture.jobs.Err = test.publishErr

			response := send(t, fixture.app, http.MethodPost,
				fmt.Sprintf("/events/%s/photos/%s/complete", eventID, photoID), "")

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if test.wantStatus != fiber.StatusOK {
				body := errorBody(t, response)
				if body.Error != test.wantCode {
					t.Fatalf("error code = %q, want %q", body.Error, test.wantCode)
				}
				// Asserted only where a case names one: a 500's message is a
				// constant the handler owns, and pinning every one of them here
				// would make the text of an internal error a test fixture.
				if test.wantReason != "" && body.Message != test.wantReason {
					t.Fatalf("reason = %q, want %q", body.Message, test.wantReason)
				}
			} else {
				var photo models.Photo
				decodeResponse(t, response, &photo)

				want := models.PhotoStatusUploaded
				if test.wantQueued {
					want = models.PhotoStatusQueued
				}
				if photo.Status != want {
					t.Errorf("status = %q, want %q", photo.Status, want)
				}

				if test.wantQueued {
					if len(fixture.jobs.Published) != 1 {
						t.Fatalf("published %d jobs, want 1", len(fixture.jobs.Published))
					}
					job := fixture.jobs.Published[0]
					// The message has to name the object that was confirmed, and
					// its key has to be the one a result will be correlated by.
					if job.PhotoID != photoID || job.EventID != eventID {
						t.Errorf("job names photo %s of event %s, want %s of %s", job.PhotoID, job.EventID, photoID, eventID)
					}
					if job.ObjectKey != objectKey {
						t.Errorf("job object key = %q, want %q", job.ObjectKey, objectKey)
					}
					if job.JobKey != contract.JobKey(eventID, photoID) {
						t.Errorf("job key = %q, want %q", job.JobKey, contract.JobKey(eventID, photoID))
					}
					// The type the body declares, without which the peer refuses
					// the message: the job queue carries the peer's scan request
					// too, so a job says that it is one.
					if job.MessageType != contract.MessageTypeJob {
						t.Errorf("job message type = %q, want %q", job.MessageType, contract.MessageTypeJob)
					}
					if job.Bucket == "" {
						t.Error("job carries no bucket, so the peer cannot fetch the object")
					}

					// The body is the row as it now is, not the snapshot this
					// request read: the move to `queued` writes queued_at, and
					// updated_at moves with every write. A client comparing this
					// body with a later listing of the same photo has to see one
					// row, and the in-memory value carried neither.
					if photo.QueuedAt == nil {
						t.Error("the queued photo came back with no queued_at, so the body is the row from before the write")
					}
					if photo.UpdatedAt.IsZero() {
						t.Error("the queued photo came back with no updated_at, so the body is the row from before the write")
					}
				} else {
					// The attempt is what has to happen; the status above is what
					// has to reflect that it failed.
					if len(fixture.jobs.Published) == 0 {
						t.Error("nothing was published, so this case proves nothing about a failed publish")
					}
					if len(fixture.photos.Queued) != 0 {
						t.Errorf("a failed publish still marked the photo queued: %v", fixture.photos.Queued)
					}
				}
			}

			// A refused upload must leave no object behind: the row still names
			// the key, so bytes nothing will ever process would stay in the
			// bucket forever.
			if test.wantDelete {
				// Both objects: the client PUT the thumbnail as well as the
				// original, and the thumbnail's key is derived rather than
				// stored, so this is the only place that knows to remove it.
				want := []string{
					test.photo.ObjectKey,
					fmt.Sprintf("events/%s/thumbnails/%s.jpg", test.photo.EventID, test.photo.ID),
				}
				if !reflect.DeepEqual(fixture.blobs.Deleted, want) {
					t.Errorf("deleted = %v, want %v", fixture.blobs.Deleted, want)
				}
				if reason := fixture.photos.Failed[photoID]; reason != test.wantReason {
					t.Errorf("failure code = %q, want %q", reason, test.wantReason)
				}
				// A *rejected* upload must not be recorded as uploaded.
				if len(fixture.photos.Uploaded) != 0 {
					t.Errorf("a rejected upload marked %v uploaded", fixture.photos.Uploaded)
				}
				return
			}

			// An accepted upload that still removes something: the oversized
			// thumbnail went, and the row must not name it afterwards.
			if test.wantThumbnailDropped {
				want := []string{fmt.Sprintf("events/%s/thumbnails/%s.jpg", test.photo.EventID, test.photo.ID)}
				if !reflect.DeepEqual(fixture.blobs.Deleted, want) {
					t.Errorf("deleted = %v, want %v", fixture.blobs.Deleted, want)
				}
				if key := fixture.photos.Photo.ThumbnailKey; key != "" {
					t.Errorf("an oversized thumbnail was recorded as %q", key)
				}
				return
			}

			// Every object-store lookup from the request path is bounded, the
			// thumbnail's included. That one used to inherit the request's own
			// thirty seconds rather than this call's fifteen, so a stalled bucket
			// cost the whole request.
			if fixture.blobs.StatCalls > 0 && !fixture.blobs.StatHadDeadline {
				t.Error("an object-store lookup from the request path carried no deadline of its own")
			}

			if len(fixture.blobs.Deleted) != 0 {
				t.Errorf("an accepted upload deleted %v", fixture.blobs.Deleted)
			}

			switch {
			case !test.mayWrite:
				// The guard runs before the handler is entered, so an ordinary
				// user's request never reaches the photo — the same protection
				// the ownership check used to give, one layer earlier.
				if len(fixture.photos.Finds) != 0 {
					t.Errorf("an ordinary user's request read %d photos", len(fixture.photos.Finds))
				}
			case test.wantStatus == fiber.StatusOK:
				if !reflect.DeepEqual(fixture.photos.Uploaded, []uuid.UUID{photoID}) {
					t.Errorf("uploaded = %v, want [%s]", fixture.photos.Uploaded, photoID)
				}
			}

			if len(fixture.photos.Failed) != 0 {
				t.Errorf("a photo was marked failed %v without being rejected", fixture.photos.Failed)
			}
		})
	}
}

// TestTheLostRacePathSniffsAThumbnailBeforeRecordingIt covers a confirmation that
// read the photo pending and then lost the race to a peer's: `MarkUploaded`
// refuses it, after the thumbnail was already recorded. Recorded without sniffing
// it, that is the one format check in the pipeline a client skips by sending the
// same request twice at once, and bytes the README says are decided by sniffing
// end up stored and served.
//
// The passing case is here so the first cannot be satisfied by refusing every
// thumbnail this path is offered.
func TestTheLostRacePathSniffsAThumbnailBeforeRecordingIt(t *testing.T) {
	tests := []struct {
		name         string
		thumbnail    []byte
		wantRecorded bool
	}{
		{name: "a zip at the thumbnail key is not recorded", thumbnail: zipSignature},
		{name: "a png at the thumbnail key is recorded", thumbnail: pngSignature, wantRecorded: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			eventID, photoID := uuid.New(), uuid.New()
			objectKey := fmt.Sprintf("events/%s/%s.jpg", eventID, photoID)
			thumbnailKey := objectkey.Thumbnail(eventID, photoID)

			fixture := newEventsFixture(t, callerID.String())
			// Read as pending, with the write refused below as a peer's
			// confirmation having moved the row first.
			fixture.photos.Photo = &models.Photo{
				ID: photoID, EventID: eventID, Bucket: "test-bucket",
				ObjectKey: objectKey, Status: models.PhotoStatusPending,
			}
			fixture.photos.UploadErr = interfaces.ErrIllegalTransition
			fixture.blobs.StatSize = 1024
			fixture.blobs.Prefix = pngSignature
			// The original is an image; only the object at the thumbnail key is
			// the case under test, and one Prefix value cannot express both.
			fixture.blobs.PrefixOnCall = func(_ int, key string) ([]byte, bool) {
				if key == thumbnailKey {
					return test.thumbnail, true
				}
				return nil, false
			}

			response := send(t, fixture.app, http.MethodPost,
				fmt.Sprintf("/events/%s/photos/%s/complete", eventID, photoID), "")

			if response.StatusCode != fiber.StatusOK {
				t.Fatalf("status = %d, want %d — a lost race is not a failure the client can act on",
					response.StatusCode, fiber.StatusOK)
			}

			recorded, ok := fixture.photos.Thumbnails[photoID]
			if ok != test.wantRecorded {
				t.Fatalf("thumbnail recorded = %q, want recorded = %v", recorded, test.wantRecorded)
			}
			if test.wantRecorded {
				if recorded != thumbnailKey {
					t.Errorf("recorded %q, want the derived %q", recorded, thumbnailKey)
				}
				return
			}

			// Rejected thumbnail is removed, not left in the bucket for the
			// download path to find and serve.
			if !reflect.DeepEqual(fixture.blobs.Deleted, []string{thumbnailKey}) {
				t.Errorf("deleted = %v, want [%s]", fixture.blobs.Deleted, thumbnailKey)
			}
		})
	}
}

func TestListPhotos(t *testing.T) {
	eventID := uuid.New()
	photo := models.Photo{
		ID:            uuid.New(),
		EventID:       eventID,
		Status:        models.PhotoStatusCompleted,
		ObjectKey:     fmt.Sprintf("events/%s/%s.jpg", eventID, uuid.New()),
		ThumbnailKey:  "events/thumb.jpg",
		FacesDetected: 2,
	}

	tests := []struct {
		name       string
		target     string
		wantFilter bool
		// wantCount is what the fake count returns, which stands in for how many
		// rows the same filter would page through.
		wantCount int64
	}{
		{name: "mine=true narrows an administrator to their own", target: "?mine=true", wantFilter: true, wantCount: 2},
		{name: "an administrator's absent mine lists the whole event", target: "", wantFilter: false, wantCount: 7},
		{name: "an administrator's mine=false lists the whole event", target: "?mine=false", wantFilter: false, wantCount: 7},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, callerID.String())
			fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation", PhotoCount: 7}
			fixture.photos.Listed = []models.Photo{photo}
			fixture.photos.Count = test.wantCount

			response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos"+test.target, "")

			if response.StatusCode != fiber.StatusOK {
				t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
			}

			if test.wantFilter {
				if fixture.photos.UserFilter == nil {
					t.Fatal("mine=true passed no user filter, so the listing is not scoped to the caller")
				}
				if *fixture.photos.UserFilter != callerID {
					t.Errorf("user filter = %s, want %s", *fixture.photos.UserFilter, callerID)
				}
			} else if fixture.photos.UserFilter != nil {
				t.Errorf("the listing was filtered by %s, want every photo", *fixture.photos.UserFilter)
			}

			// The total has to be counted over the same filter the page used.
			// Reporting the event's photo count here would tell a client paging
			// `mine` that there are more of its photos to fetch, and leave it
			// walking pages that never fill.
			if fixture.photos.CountCalls == 0 {
				t.Fatal("the listing reported a total without counting anything")
			}
			if test.wantFilter {
				if fixture.photos.CountUserFilter == nil || *fixture.photos.CountUserFilter != callerID {
					t.Error("the total was not counted over the same user filter as the page")
				}
			} else if fixture.photos.CountUserFilter != nil {
				t.Errorf("the total was counted over user %s, want the whole event", *fixture.photos.CountUserFilter)
			}

			var body struct {
				Photos []service.PhotoView `json:"photos"`
				Total  int64               `json:"total"`
			}
			decodeResponse(t, response, &body)

			if len(body.Photos) != 1 {
				t.Fatalf("photos = %d, want 1", len(body.Photos))
			}
			if body.Total != test.wantCount {
				t.Errorf("total = %d, want %d", body.Total, test.wantCount)
			}
			if body.Photos[0].URL == "" {
				t.Error("a listed photo has no display URL")
			}
			if body.Photos[0].ThumbnailURL == "" {
				t.Error("a photo with a thumbnail key has no thumbnail URL")
			}
			if body.Photos[0].Status != models.PhotoStatusCompleted || body.Photos[0].FacesDetected != 2 {
				t.Errorf("photo = %+v, want the stored status and face count", body.Photos[0])
			}
		})
	}
}

func TestStalePhotos(t *testing.T) {
	eventID := uuid.New()
	// The route answers for an event, so it reads one first — a client polling a
	// deleted event has to be told it is gone rather than left waiting forever.
	existing := func(f *eventsFixture) {
		f.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
	}

	t.Run("an absent since looks back a short window", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		existing(fixture)
		before := time.Now()

		response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos/stale", "")

		if response.StatusCode != fiber.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
		}
		_ = response.Body.Close()

		since := fixture.photos.ChangedSince
		if since.After(before) || since.Before(before.Add(-6*time.Minute)) {
			t.Errorf("since = %s, want a window of minutes before %s", since, before)
		}
		if fixture.photos.ChangedLimit != 50 {
			t.Errorf("limit = %d, want the default page size 50", fixture.photos.ChangedLimit)
		}
	})

	t.Run("an event that does not exist is not a short window", func(t *testing.T) {
		// Without reading the event first, this route answers 200 with an empty
		// list forever, and a client polling a deleted event waits for progress
		// on something that is gone. Every other route naming an event answers
		// 404 for a missing one.
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = nil

		response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos/stale", "")

		if response.StatusCode != fiber.StatusNotFound {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusNotFound)
		}
		if code := errorBody(t, response).Error; code != "event_not_found" {
			t.Fatalf("error code = %q, want event_not_found", code)
		}
		if fixture.photos.ChangedLimit != 0 {
			t.Error("a missing event still queried its photos")
		}
	})

	t.Run("a listing that fails is an internal error", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
		fixture.photos.ListErr = errors.New("connection refused")
		fixture.photos.ChangedErr = errors.New("connection refused")

		for _, target := range []string{
			"/events/" + eventID.String() + "/photos",
			"/events/" + eventID.String() + "/photos/stale",
		} {
			response := send(t, fixture.app, http.MethodGet, target, "")
			if response.StatusCode != fiber.StatusInternalServerError {
				t.Fatalf("%s: status = %d, want %d", target, response.StatusCode, fiber.StatusInternalServerError)
			}
			if code := errorBody(t, response).Error; code != "internal_error" {
				t.Fatalf("%s: error code = %q, want internal_error", target, code)
			}
			_ = response.Body.Close()
		}
	})

	t.Run("a photo whose URL cannot be signed fails the listing", func(t *testing.T) {
		// A presign is local computation, so an error here is a configuration or
		// credentials problem — and a client that receives photos it cannot
		// display has been told something false.
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
		photo := models.Photo{ID: uuid.New(), EventID: eventID, ObjectKey: "events/x/a.jpg", Status: models.PhotoStatusCompleted}
		fixture.photos.Listed = []models.Photo{photo}
		fixture.photos.Changed = []models.Photo{photo}
		fixture.blobs.PresignErr = errors.New("no credentials")

		response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos", "")
		if response.StatusCode != fiber.StatusInternalServerError {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusInternalServerError)
		}
		_ = response.Body.Close()
	})

	t.Run("a since that is not a timestamp is refused", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		existing(fixture)

		response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos/stale?since=yesterday", "")

		if response.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusBadRequest)
		}
		if code := errorBody(t, response).Error; code != "validation_error" {
			t.Fatalf("error code = %q, want validation_error", code)
		}
		if !fixture.photos.ChangedSince.IsZero() {
			t.Errorf("the listing was queried with %s, want no query at all", fixture.photos.ChangedSince)
		}
	})
}

func TestDeleteEvent(t *testing.T) {
	eventID := uuid.New()
	keys := []string{"events/" + eventID.String() + "/a.jpg", "events/" + eventID.String() + "/b.jpg"}

	tests := []struct {
		name   string
		userID string
		// mayWrite is whether the caller is an administrator. False means the
		// ordinary user's app, where the guard refuses the request before the
		// handler runs — so the case that sets it expects a 403, not the 404 the
		// service used to answer a caller who did not own the event.
		mayWrite    bool
		deleteErr   error
		keysErr     error
		wantStatus  int
		wantCode    string
		wantDeleted bool
	}{
		{
			name:        "an owner deletes the event and its objects",
			userID:      callerID.String(),
			mayWrite:    true,
			wantStatus:  fiber.StatusNoContent,
			wantDeleted: true,
		},
		{
			name:       "an ordinary user cannot delete an event",
			userID:     strangerID.String(),
			mayWrite:   false,
			wantStatus: fiber.StatusForbidden,
			wantCode:   "forbidden",
		},
		{
			// The keys are read before the rows go, because afterwards nothing
			// names them. A failure there has to stop the delete rather than
			// leave objects no row points at.
			name:       "the object list cannot be read",
			userID:     callerID.String(),
			mayWrite:   true,
			keysErr:    errors.New("connection refused"),
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			name:      "a storage failure does not resurrect the event",
			userID:    callerID.String(),
			mayWrite:  true,
			deleteErr: fmt.Errorf("storage is unreachable"),
			// The rows are the record; the objects are a cache of them. An
			// event that still exists because the bucket was briefly
			// unreachable is worse than an orphan nothing points at.
			wantStatus:  fiber.StatusNoContent,
			wantDeleted: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			newFixture := newEventsFixture
			if !test.mayWrite {
				newFixture = newUserEventsFixture
			}
			fixture := newFixture(t, test.userID)
			fixture.events.Event = &models.Event{ID: eventID}
			fixture.events.Keys = keys
			fixture.events.KeysErr = test.keysErr
			fixture.blobs.DeleteErr = test.deleteErr

			response := send(t, fixture.app, http.MethodDelete, "/events/"+eventID.String(), "")

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if !test.wantDeleted {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				if len(fixture.events.DeletedIDs) != 0 || len(fixture.blobs.Deleted) != 0 {
					t.Fatalf("a refused delete removed rows %v and objects %v", fixture.events.DeletedIDs, fixture.blobs.Deleted)
				}
				return
			}
			_ = response.Body.Close()

			if !reflect.DeepEqual(fixture.events.DeletedIDs, []uuid.UUID{eventID}) {
				t.Errorf("deleted ids = %v, want [%s]", fixture.events.DeletedIDs, eventID)
			}

			// From the bucket each photo was stored against, not the configured
			// one. The two differ here on purpose: reading configuration would
			// delete from wherever it points today, which is not where the peer
			// was told to fetch the objects from.
			if got := fixture.blobs.DeletedFrom[testutil.PhotoBucket]; !reflect.DeepEqual(got, keys) {
				t.Errorf("deleted from %q: %v, want %v", testutil.PhotoBucket, got, keys)
			}
			// Nothing else: the event has no cover, and an upload that was never
			// confirmed is the sweep's to remove.
			if got := fixture.blobs.DeletedFrom[testutil.EventsSettings().Bucket]; len(got) != 0 {
				t.Errorf("deleted from the configured bucket %q: %v, want nothing", testutil.EventsSettings().Bucket, got)
			}
		})
	}
}

// TestMalformedPathIDs covers the shape of an id, which is a client error and
// never a not-found: answering 404 would suggest the resource exists.
func TestMalformedPathIDs(t *testing.T) {
	tests := []struct {
		name   string
		method string
		target string
	}{
		{name: "a malformed event id", method: http.MethodGet, target: "/events/not-a-uuid"},
		{name: "a malformed event id on a delete", method: http.MethodDelete, target: "/events/not-a-uuid"},
		{name: "a malformed photo id", method: http.MethodPost, target: "/events/" + uuid.New().String() + "/photos/not-a-uuid/complete"},
		{name: "a malformed event id on a listing", method: http.MethodGet, target: "/events/not-a-uuid/photos"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, callerID.String())

			response := send(t, fixture.app, test.method, test.target, "")

			if response.StatusCode != fiber.StatusBadRequest {
				t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusBadRequest)
			}
			if code := errorBody(t, response).Error; code != "validation_error" {
				t.Fatalf("error code = %q, want validation_error", code)
			}
		})
	}
}

func TestARetriedConfirmationIsNotAConflict(t *testing.T) {
	// The client POSTs complete, the service does the work, and the response is
	// lost to a proxy timeout. The retry is the request a client is most likely
	// to make, and the row it names is now `queued` — past the state the
	// confirmation moves out of. Answering a conflict would report a failure for
	// work that is done, and nothing could re-confirm it afterwards.
	eventID := uuid.New()
	photoID := uuid.New()

	fixture := newEventsFixture(t, callerID.String())
	fixture.photos.Photo = &models.Photo{
		ID: photoID, EventID: eventID, Bucket: "test-bucket",
		ObjectKey: fmt.Sprintf("events/%s/%s.jpg", eventID, photoID),
		Status:    models.PhotoStatusQueued,
	}
	fixture.blobs.StatSize = 1024
	fixture.blobs.Prefix = pngSignature
	fixture.photos.UploadErr = interfaces.ErrIllegalTransition

	response := send(t, fixture.app, http.MethodPost,
		fmt.Sprintf("/events/%s/photos/%s/complete", eventID, photoID), "")

	if response.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want %d — a retried confirmation is a success, not a conflict",
			response.StatusCode, fiber.StatusOK)
	}

	var photo models.Photo
	decodeResponse(t, response, &photo)
	if photo.Status != models.PhotoStatusQueued {
		t.Errorf("status = %q, want the row the service already has", photo.Status)
	}
}

func TestTheProgressCursorCarriesAnID(t *testing.T) {
	// A batch is inserted in one statement and every row of it carries the same
	// timestamp, so a time alone cannot say where one page ended. Without the id
	// half, a batch larger than a page is half-visible for good: the client
	// advances to the batch's timestamp, and the rows past the first page never
	// satisfy "greater than" it again.
	eventID := uuid.New()
	cursor := uuid.New()
	last := uuid.New()

	t.Run("the cursor is passed through", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}

		response := send(t, fixture.app, http.MethodGet,
			"/events/"+eventID.String()+"/photos/stale?after="+cursor.String(), "")

		if response.StatusCode != fiber.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
		}
		_ = response.Body.Close()

		if fixture.photos.ChangedAfter != cursor {
			t.Errorf("the repository was given cursor %s, want %s", fixture.photos.ChangedAfter, cursor)
		}
	})

	t.Run("the next cursor is the last photo of the page", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
		fixture.photos.Changed = []models.Photo{{
			ID: last, EventID: eventID, ObjectKey: "events/x/a.jpg",
			Status:    models.PhotoStatusQueued,
			UpdatedAt: time.Now(),
		}}

		response := send(t, fixture.app, http.MethodGet,
			"/events/"+eventID.String()+"/photos/stale", "")

		if response.StatusCode != fiber.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
		}

		var body struct {
			NextAfter uuid.UUID `json:"next_after"`
			NextSince time.Time `json:"next_since"`
		}
		decodeResponse(t, response, &body)
		if body.NextAfter != last {
			t.Errorf("next_after = %s, want the last photo %s", body.NextAfter, last)
		}
		// Both halves, because they are compared as a row: the id alone against
		// an unchanged `since` re-serves every row with a later timestamp.
		if body.NextSince.IsZero() {
			t.Error("the page carried no time half, so the cursor cannot advance")
		}
	})

	t.Run("an empty page gives the caller its own cursor back", func(t *testing.T) {
		// Nothing changed, so the poller must not move. The zero value would move
		// it backwards: omitempty cannot omit a [16]byte uuid, so it reaches the
		// client as the nil uuid and the beginning of time, and the next poll is
		// then served the event's whole history from its first row — forever.
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}

		since := time.Now().Add(-time.Minute).UTC().Truncate(time.Second)
		response := send(t, fixture.app, http.MethodGet,
			"/events/"+eventID.String()+"/photos/stale?after="+cursor.String()+"&since="+since.Format(time.RFC3339), "")

		if response.StatusCode != fiber.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
		}

		var body struct {
			Photos    []service.PhotoView `json:"photos"`
			NextAfter uuid.UUID           `json:"next_after"`
			NextSince time.Time           `json:"next_since"`
		}
		decodeResponse(t, response, &body)

		if len(body.Photos) != 0 {
			t.Fatalf("photos = %v, want none", body.Photos)
		}
		if body.NextAfter != cursor {
			t.Errorf("next_after = %s, want the caller's own cursor %s", body.NextAfter, cursor)
		}
		if !body.NextSince.Equal(since) {
			t.Errorf("next_since = %s, want %s", body.NextSince, since)
		}
	})

	t.Run("a malformed cursor is refused", func(t *testing.T) {
		// Refused rather than ignored: falling back to the first page would
		// re-serve the window and leave a client paging a batch on the same rows
		// forever.
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.Event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}

		response := send(t, fixture.app, http.MethodGet,
			"/events/"+eventID.String()+"/photos/stale?after=not-a-uuid", "")

		if response.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestListEvents(t *testing.T) {
	first := models.Event{ID: uuid.New(), OwnerID: strangerID, Name: "Convocation", PhotoCount: 4}
	second := models.Event{ID: uuid.New(), OwnerID: strangerID, Name: "Farewell", PhotoCount: 0}

	tests := []struct {
		name       string
		target     string
		listErr    error
		countErr   error
		wantStatus int
		wantCode   string
		wantLimit  int
		wantOffset int
		wantQuery  string
	}{
		{
			// Trimmed, and handed to the page and to the total alike.
			name:       "a search is trimmed and passed through",
			target:     "/events?q=%20Conv%20",
			wantStatus: fiber.StatusOK,
			wantLimit:  50,
			wantQuery:  "Conv",
		},
		{
			name:       "a search longer than a name can be is refused",
			target:     "/events?q=" + strings.Repeat("a", 201),
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a page of events with the total",
			target:     "/events",
			wantStatus: fiber.StatusOK,
			wantLimit:  50,
			wantOffset: 0,
		},
		{
			name:       "the client's page is passed through",
			target:     "/events?limit=5&offset=10",
			wantStatus: fiber.StatusOK,
			wantLimit:  5,
			wantOffset: 10,
		},
		{
			// A malformed page is refused rather than ignored: serving the first
			// page because "limit" arrived as "abc" hides a client bug behind a
			// response that looks fine.
			name:       "a limit that is not a number",
			target:     "/events?limit=abc",
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a negative offset",
			target:     "/events?offset=-1",
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "the repository fails",
			target:     "/events",
			listErr:    errors.New("connection refused"),
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			name:       "the count fails",
			target:     "/events",
			countErr:   errors.New("connection refused"),
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, callerID.String())
			fixture.events.Listed = []models.Event{first, second}
			fixture.events.Total = 2
			fixture.events.ListErr = test.listErr
			fixture.events.CountErr = test.countErr

			response := send(t, fixture.app, http.MethodGet, test.target, "")

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if test.wantStatus != fiber.StatusOK {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				return
			}

			var body struct {
				Events []models.Event `json:"events"`
				Total  int64          `json:"total"`
			}
			decodeResponse(t, response, &body)

			if len(body.Events) != 2 {
				t.Errorf("events = %d, want 2", len(body.Events))
			}
			// The count of everything, not of this page, so a client can tell
			// whether another page exists.
			if body.Total != 2 {
				t.Errorf("total = %d, want 2", body.Total)
			}
			if fixture.events.LastListLim != test.wantLimit || fixture.events.LastListOff != test.wantOffset {
				t.Errorf("the repository was asked for limit=%d offset=%d, want %d/%d",
					fixture.events.LastListLim, fixture.events.LastListOff, test.wantLimit, test.wantOffset)
			}
			if fixture.events.LastListQuery != test.wantQuery || fixture.events.LastCountQuery != test.wantQuery {
				t.Errorf("the page was searched for %q and the total for %q, want %q for both",
					fixture.events.LastListQuery, fixture.events.LastCountQuery, test.wantQuery)
			}
		})
	}
}

func TestGetEvent(t *testing.T) {
	eventID := uuid.New()

	tests := []struct {
		name       string
		event      *models.Event
		findErr    error
		wantStatus int
		wantCode   string
	}{
		{
			// The owner is not the caller and it is still readable, because this
			// is the administrator's app — the fixture's default — for whom
			// nothing is narrowed. It is not a statement that any signed-in
			// caller sees any event: an ordinary user sees only the ones holding
			// a photo their face was matched in, and those cases use
			// newUserEventsFixture.
			name:       "an administrator reads an event they do not own",
			event:      &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation", PhotoCount: 7},
			wantStatus: fiber.StatusOK,
		},
		{
			// The same answer the repository gives an event the caller may not
			// see, because the visibility filter is part of the lookup rather
			// than a check after it: "no such row" and "not one you appear in"
			// are one result, and a client cannot tell them apart.
			name:       "a missing event",
			wantStatus: fiber.StatusNotFound,
			wantCode:   "event_not_found",
		},
		{
			name:       "the repository fails",
			findErr:    errors.New("connection refused"),
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, callerID.String())
			fixture.events.Event = test.event
			fixture.events.FindErr = test.findErr

			response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String(), "")

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if test.wantStatus != fiber.StatusOK {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				return
			}

			var event models.Event
			decodeResponse(t, response, &event)
			if event.ID != test.event.ID || event.PhotoCount != test.event.PhotoCount {
				t.Errorf("read back %+v, want %+v", event, test.event)
			}
		})
	}
}

func TestLimitsReportsTheConfiguredValues(t *testing.T) {
	settings := testutil.EventsSettings()
	settings.MaxUploadBytes = 25 << 20
	settings.MaxBatchSize = 40
	newApp := func(admin bool) *fiber.App {
		eventService, err := service.NewEventService(&testutil.FakeEvents{}, &testutil.FakePhotos{}, &testutil.FakeFaces{},
			&testutil.FakeResults{}, &testutil.FakeBlobs{}, &testutil.FakeJobs{}, settings)
		if err != nil {
			t.Fatalf("NewEventService: %v", err)
		}
		handler := handlers.NewEventHandler(eventService)
		app := fiber.New()
		api := app.Group("/events", func(c fiber.Ctx) error {
			c.Locals("user_id", callerID.String())
			c.Locals("is_admin", admin)
			return c.Next()
		})
		// Before /:eventID, or "limits" would be read as an event id.
		api.Get("/limits", middleware.RequireAdmin(), handler.Limits)
		api.Get("/:eventID", handler.Get)
		return app
	}

	t.Run("an administrator reads them", func(t *testing.T) {
		response := send(t, newApp(true), http.MethodGet, "/events/limits", "")
		if response.StatusCode != fiber.StatusOK {
			t.Fatalf("status = %d, want 200", response.StatusCode)
		}
		var got map[string]int64
		decodeResponse(t, response, &got)
		want := map[string]int64{"max_upload_bytes": 26214400, "max_upload_batch": 40}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("body = %v, want %v", got, want)
		}
	})

	t.Run("a non-administrator is refused", func(t *testing.T) {
		response := send(t, newApp(false), http.MethodGet, "/events/limits", "")
		if response.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status = %d, want 403", response.StatusCode)
		}
	})
}
