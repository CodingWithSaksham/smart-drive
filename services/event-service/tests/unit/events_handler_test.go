package unit_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The fakes below are hand-written. They record the calls that matter to an
// assertion and return whatever the test configured, which is all these routes
// need — and the compile-time assertions keep a fake honest when an interface
// grows a method.
var (
	_ interfaces.EventRepository           = (*fakeEvents)(nil)
	_ interfaces.PhotoRepository           = (*fakePhotos)(nil)
	_ interfaces.PhotoFaceRepository       = (*fakeFaces)(nil)
	_ interfaces.ProcessedResultRepository = (*fakeResults)(nil)
	_ interfaces.Blobs                     = (*fakeBlobs)(nil)
	_ interfaces.JobPublisher              = (*fakeJobs)(nil)
)

// fakeJobs records what was published, so a test can assert the message rather
// than only that something was sent.
type fakeJobs struct {
	err error
	// errOnCall fails a chosen attempt by its 1-based number, so a test can fail
	// one photo in a sweep without failing the rest.
	errOnCall func(attempt int) error
	// onPublish runs on the goroutine that published, which is how a test
	// observes a background sweeper without reading the slice it appends to.
	onPublish func()
	publish   []contract.Job
}

func (f *fakeJobs) PublishJob(_ context.Context, job contract.Job) error {
	if f.onPublish != nil {
		f.onPublish()
	}
	f.publish = append(f.publish, job)

	if f.errOnCall != nil {
		if err := f.errOnCall(len(f.publish)); err != nil {
			return err
		}
	}
	return f.err
}

// fakeFaces records what a result asked to store, which is how a test asserts
// that matches were replaced rather than appended.
type fakeFaces struct {
	replaceErr     error
	replaceCalls   int
	replacePhotoID uuid.UUID
	replaceEventID uuid.UUID
	replaced       []models.Match
}

func (f *fakeFaces) ReplaceMatches(_ context.Context, photoID, eventID uuid.UUID, matches []models.Match) error {
	f.replaceCalls++
	f.replacePhotoID = photoID
	f.replaceEventID = eventID
	if f.replaceErr != nil {
		return f.replaceErr
	}
	f.replaced = matches
	return nil
}

// fakeResults is the delivery ledger: it keeps one timestamp per job key, which
// is exactly the rule the real one enforces in SQL.
type fakeResults struct {
	latest    time.Time
	seen      bool
	unapplied bool
	recordErr error
	markErr   error
	applied   []string
	recorded  []string
}

func (f *fakeResults) MarkApplied(_ context.Context, jobKey string) error {
	if f.markErr != nil {
		return f.markErr
	}
	f.applied = append(f.applied, jobKey)
	// The marker clears with the write, exactly as the SQL does it: a claim that
	// has been applied is not one a redelivery may take again. A double that left
	// it set would admit a delivery the database refuses, and would prove a rule
	// the real ledger does not have.
	f.unapplied = false
	return nil
}

func (f *fakeResults) Record(_ context.Context, jobKey string, _ uuid.UUID, processedAt time.Time) (bool, error) {
	if f.recordErr != nil {
		return false, f.recordErr
	}
	// The rule the repository enforces in SQL, restated — and it has to stay
	// restated correctly, because nothing else checks it: the repository's own
	// guard runs in Postgres and these tests never reach a database.
	//
	// A write lands when the result is newer than the record, or when the record
	// was claimed and never applied. That second branch is what makes a crashed
	// attempt retryable, and it applies only to a result that is not *older* than
	// the claim — otherwise a redelivered older result would take the unapplied
	// claim and overwrite a newer one's work.
	newer := processedAt.After(f.latest)
	retryOfClaim := f.unapplied && !processedAt.Before(f.latest)
	if f.seen && !newer && !retryOfClaim {
		return false, nil
	}
	f.seen = true
	f.latest = processedAt
	f.recorded = append(f.recorded, jobKey)
	// A fresh claim is unapplied, so a redelivery of it lands again — which is
	// what makes a crashed attempt retryable rather than mistaken for a
	// finished one.
	f.unapplied = true
	return true, nil
}

type fakeEvents struct {
	createErr  error
	findErr    error
	event      *models.Event
	listErr    error
	countErr   error
	changedErr error
	list       []models.Event
	total      int64
	owns       bool
	ownsErr    error
	keys       []string
	keysErr    error
	deleteErr  error

	created     []*models.Event
	ownerships  int
	keyLookups  int
	deletedIDs  []uuid.UUID
	lastListLim int
	lastListOff int
}

func (f *fakeEvents) Create(_ context.Context, event *models.Event) error {
	f.created = append(f.created, event)
	return f.createErr
}

func (f *fakeEvents) FindByID(_ context.Context, _ uuid.UUID) (*models.Event, error) {
	if f.findErr != nil {
		return nil, f.findErr
	}
	if f.event == nil {
		return nil, interfaces.ErrEventNotFound
	}
	event := *f.event
	return &event, nil
}

func (f *fakeEvents) List(_ context.Context, limit, offset int) ([]models.Event, error) {
	f.lastListLim, f.lastListOff = limit, offset
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.list, nil
}

func (f *fakeEvents) Count(_ context.Context) (int64, error) {
	// Its own error field, so a test can fail the count without failing the
	// page — the listing reads one and then the other, and only a separate
	// failure tells the two paths apart.
	if f.countErr != nil {
		return 0, f.countErr
	}
	if f.listErr != nil {
		return 0, f.listErr
	}
	return f.total, nil
}

func (f *fakeEvents) Delete(_ context.Context, id uuid.UUID) error {
	f.deletedIDs = append(f.deletedIDs, id)
	return f.deleteErr
}

func (f *fakeEvents) OwnsEvent(_ context.Context, _, _ uuid.UUID) (bool, error) {
	f.ownerships++
	return f.owns, f.ownsErr
}

func (f *fakeEvents) ListObjectKeys(_ context.Context, _ uuid.UUID) ([]interfaces.ObjectRef, error) {
	if f.keysErr != nil {
		return nil, f.keysErr
	}

	// Deliberately not the bucket `eventsSettings` configures. The delete must
	// use the bucket each photo was stored against, and returning the configured
	// one here would make that indistinguishable from reading configuration.
	refs := make([]interfaces.ObjectRef, 0, len(f.keys))
	for _, key := range f.keys {
		refs = append(refs, interfaces.ObjectRef{Bucket: photoBucket, Key: key})
	}
	return refs, nil
}

type fakePhotos struct {
	batchErr   error
	findErr    error
	photo      *models.Photo
	listErr    error
	changedErr error
	list       []models.Photo
	changed    []models.Photo
	markErr    error
	uploadErr  error

	batches         [][]models.Photo
	finds           []uuid.UUID
	count           int64
	countErr        error
	countCalls      int
	countEventID    uuid.UUID
	countUserFilter *uuid.UUID
	listCalls       int
	userFilter      *uuid.UUID
	lastListLim     int
	lastListOff     int
	changedSince    time.Time
	changedAfter    uuid.UUID
	changedLimit    int
	uploaded        []uuid.UUID
	failed          map[uuid.UUID]string
	completed       []uuid.UUID
	facesDetected   int
	queued          []uuid.UUID
	thumbnailErr    error
	thumbnails      map[uuid.UUID]string

	// the reconciler's work queue
	stale            []models.Photo
	staleErr         error
	staleStatuses    []models.PhotoStatus
	staleCutoff      time.Time
	staleHadDeadline bool
}

func (f *fakePhotos) CountByEvent(_ context.Context, eventID uuid.UUID, userID *uuid.UUID) (int64, error) {
	if f.countErr != nil {
		return 0, f.countErr
	}
	f.countCalls++
	f.countEventID = eventID
	f.countUserFilter = userID
	return f.count, nil
}

func (f *fakePhotos) CreateBatch(_ context.Context, photos []models.Photo) error {
	if f.batchErr != nil {
		return f.batchErr
	}
	batch := make([]models.Photo, len(photos))
	copy(batch, photos)
	f.batches = append(f.batches, batch)
	return nil
}

func (f *fakePhotos) FindByID(_ context.Context, id uuid.UUID) (*models.Photo, error) {
	f.finds = append(f.finds, id)
	if f.findErr != nil {
		return nil, f.findErr
	}
	if f.photo == nil {
		return nil, interfaces.ErrPhotoNotFound
	}
	photo := *f.photo
	return &photo, nil
}

func (f *fakePhotos) FindByJobKey(_ context.Context, _ string) (*models.Photo, error) {
	return f.photo, f.findErr
}

func (f *fakePhotos) ListByEvent(_ context.Context, _ uuid.UUID, userID *uuid.UUID, limit, offset int) ([]models.Photo, error) {
	f.listCalls++
	f.lastListLim, f.lastListOff = limit, offset
	f.userFilter = nil
	if userID != nil {
		filter := *userID
		f.userFilter = &filter
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.list, nil
}

func (f *fakePhotos) ListChangedSince(_ context.Context, _ uuid.UUID, since time.Time, after uuid.UUID, limit int) ([]models.Photo, error) {
	f.changedSince, f.changedAfter, f.changedLimit = since, after, limit
	if f.changedErr != nil {
		return nil, f.changedErr
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.changed, nil
}

// applyWrite is the stored write a mutator stands for.
//
// The service reads a row back after writing to it, so a double that only
// recorded the call would answer with the state from before it — and an
// assertion would then be checking a row that never moved. Every write touches
// updated_at for the same reason the SQL does.
func (f *fakePhotos) applyWrite(id uuid.UUID, change func(*models.Photo)) {
	if f.photo == nil || f.photo.ID != id {
		return
	}
	change(f.photo)
	f.photo.UpdatedAt = time.Now()
}

func (f *fakePhotos) MarkUploaded(_ context.Context, id uuid.UUID) error {
	if f.uploadErr != nil {
		return f.uploadErr
	}
	f.uploaded = append(f.uploaded, id)
	f.applyWrite(id, func(photo *models.Photo) { photo.Status = models.PhotoStatusUploaded })
	return nil
}

func (f *fakePhotos) SetThumbnail(_ context.Context, id uuid.UUID, key string) error {
	if f.thumbnailErr != nil {
		return f.thumbnailErr
	}
	if f.thumbnails == nil {
		f.thumbnails = map[uuid.UUID]string{}
	}
	f.thumbnails[id] = key
	f.applyWrite(id, func(photo *models.Photo) { photo.ThumbnailKey = key })
	return nil
}

func (f *fakePhotos) MarkQueued(_ context.Context, id uuid.UUID) error {
	if f.markErr != nil {
		return f.markErr
	}
	f.queued = append(f.queued, id)
	f.applyWrite(id, func(photo *models.Photo) {
		now := time.Now()
		photo.Status = models.PhotoStatusQueued
		photo.QueuedAt = &now
		photo.FailureCode = ""
	})
	return nil
}

func (f *fakePhotos) ListStale(ctx context.Context, statuses []models.PhotoStatus, cutoff time.Time, _ int) ([]models.Photo, error) {
	f.staleStatuses = statuses
	f.staleCutoff = cutoff
	// Recorded so a test can prove the sweeper bounded its own query: this one
	// runs on the process context, which has no deadline of its own.
	_, f.staleHadDeadline = ctx.Deadline()
	if f.staleErr != nil {
		return nil, f.staleErr
	}
	return f.stale, nil
}

func (f *fakePhotos) MarkCompleted(_ context.Context, id uuid.UUID, facesDetected int) error {
	if f.markErr != nil {
		return f.markErr
	}
	f.completed = append(f.completed, id)
	f.facesDetected = facesDetected
	f.applyWrite(id, func(photo *models.Photo) {
		now := time.Now()
		photo.Status = models.PhotoStatusCompleted
		photo.FacesDetected = facesDetected
		photo.CompletedAt = &now
		photo.FailureCode = ""
	})
	return nil
}

func (f *fakePhotos) MarkFailed(_ context.Context, id uuid.UUID, code string) error {
	if f.failed == nil {
		f.failed = map[uuid.UUID]string{}
	}
	f.failed[id] = code
	f.applyWrite(id, func(photo *models.Photo) {
		photo.Status = models.PhotoStatusFailed
		photo.FailureCode = code
	})
	return f.markErr
}

type fakeBlobs struct {
	statSize   int64
	statErr    error
	prefix     []byte
	prefixErr  error
	deleteErr  error
	presignErr error
	prefixN    int

	statCalls       int
	statHadDeadline bool
	// statSizeOnCall overrides the size a chosen lookup reports, so a test can
	// have a valid original and an oversized thumbnail beside it.
	statSizeOnCall func(call int) (int64, bool)
	// statErrOnCall fails a chosen lookup by its 1-based number, so a test can
	// have the original resolve and the thumbnail beside it not exist.
	statErrOnCall func(call int, key string) error

	presignedSizes []int64
	presignedKeys  []string
	deleted        []string
	deletedFrom    map[string][]string
}

func (f *fakeBlobs) PresignUpload(_ context.Context, _, objectKey string, contentLength int64) (*interfaces.PresignedUpload, error) {
	if f.presignErr != nil {
		return nil, f.presignErr
	}
	f.presignedKeys = append(f.presignedKeys, objectKey)
	f.presignedSizes = append(f.presignedSizes, contentLength)
	return &interfaces.PresignedUpload{
		URL:     "https://storage.test/upload/" + objectKey,
		Method:  http.MethodPut,
		Headers: map[string]string{"Content-Length": fmt.Sprint(contentLength)},
	}, nil
}

func (f *fakeBlobs) DeleteMany(_ context.Context, bucket string, objectKeys []string) error {
	f.deleted = append(f.deleted, objectKeys...)
	if f.deletedFrom == nil {
		f.deletedFrom = map[string][]string{}
	}
	f.deletedFrom[bucket] = append(f.deletedFrom[bucket], objectKeys...)
	return f.deleteErr
}

func (f *fakeBlobs) PresignDownload(_ context.Context, _, objectKey string, _ time.Duration) (string, error) {
	// It honours presignErr like PresignUpload does. A double that can only
	// succeed cannot stand in for code whose whole job is to handle a failure.
	if f.presignErr != nil {
		return "", f.presignErr
	}
	return "https://storage.test/download/" + objectKey, nil
}

func (f *fakeBlobs) Stat(ctx context.Context, _, key string) (int64, error) {
	// Recorded so a test can prove the caller bounded the call. The reconciler
	// runs on the process context, which has no deadline of its own, so without
	// an explicit bound one stall would end the sweeper for the process's life.
	_, f.statHadDeadline = ctx.Deadline()
	f.statCalls++
	if f.statSizeOnCall != nil {
		if size, ok := f.statSizeOnCall(f.statCalls); ok {
			return size, nil
		}
	}
	if f.statErrOnCall != nil {
		if err := f.statErrOnCall(f.statCalls, key); err != nil {
			return 0, err
		}
	}
	return f.statSize, f.statErr
}

func (f *fakeBlobs) ReadPrefix(_ context.Context, _, _ string, n int) ([]byte, error) {
	f.prefixN = n
	return f.prefix, f.prefixErr
}

func (f *fakeBlobs) Delete(_ context.Context, _, objectKey string) error {
	f.deleted = append(f.deleted, objectKey)
	return f.deleteErr
}

// The caller every test authenticates as, and one who owns nothing.
var (
	callerID   = uuid.MustParse("6f1c9d2e-5a4b-4c3d-8e2f-1b0a9c8d7e6f")
	strangerID = uuid.MustParse("9b8a7c6d-5e4f-4a3b-8c2d-1e0f9a8b7c6d")
)

// eventsSettings is the configuration under test: small, explicit limits so a
// boundary case can be written without arithmetic.
// photoBucket is the bucket the fake stores photos against, and it differs from
// the configured one on purpose — see ListObjectKeys.
const photoBucket = "photo-bucket"

func eventsSettings() service.ServiceSettings {
	return service.ServiceSettings{
		Bucket:         "test-bucket",
		MaxUploadBytes: 1 << 20,
		UploadURLTTL:   15 * time.Minute,
		MaxBatchSize:   3,
	}
}

// eventsFixture wires the handler under test to its fakes, over the routes the
// service actually registers.
type eventsFixture struct {
	events  *fakeEvents
	photos  *fakePhotos
	faces   *fakeFaces
	results *fakeResults
	blobs   *fakeBlobs
	jobs    *fakeJobs
	app     *fiber.App
}

// newEventsFixture builds the app with userID as the authenticated caller; an
// empty userID leaves the local unset, which is what a route missing the JWT
// middleware would look like.
func newEventsFixture(t *testing.T, userID string) *eventsFixture {
	t.Helper()

	events := &fakeEvents{}
	photos := &fakePhotos{}
	faces := &fakeFaces{}
	results := &fakeResults{}
	blobs := &fakeBlobs{prefix: pngSignature}
	jobs := &fakeJobs{}
	eventService, err := service.NewEventService(events, photos, faces, results, blobs, jobs, eventsSettings())
	if err != nil {
		t.Fatalf("NewEventService: %v", err)
	}
	handler := handlers.NewEventHandler(eventService)

	app := fiber.New()
	// A stand-in for middleware.JWT: it sets the same local the real middleware
	// does, and nothing else.
	api := app.Group("/events", func(c fiber.Ctx) error {
		if userID != "" {
			c.Locals("user_id", userID)
		}
		return c.Next()
	})
	api.Post("/", handler.Create)
	api.Get("/", handler.List)
	api.Get("/:eventID", handler.Get)
	api.Delete("/:eventID", handler.Delete)
	api.Post("/:eventID/uploads", handler.RequestUploads)
	api.Post("/:eventID/photos/:photoID/complete", handler.CompleteUpload)
	api.Get("/:eventID/photos", handler.ListPhotos)
	api.Get("/:eventID/photos/stale", handler.StalePhotos)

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
			fixture.events.createErr = test.createErr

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
				if len(fixture.events.created) != 0 && test.wantStatus != fiber.StatusConflict {
					t.Fatalf("a refused request still created %d events", len(fixture.events.created))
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
		name        string
		userID      string
		owns        bool
		body        string
		wantStatus  int
		wantCode    string
		wantUploads int
		wantSizes   []int64
	}{
		{
			name:        "an owner gets one presigned upload per declared size",
			userID:      owner,
			owns:        true,
			body:        `{"photos":[{"size_bytes":1024},{"size_bytes":524288}]}`,
			wantStatus:  fiber.StatusCreated,
			wantUploads: 2,
			wantSizes:   []int64{1024, 524288},
		},
		{
			name:       "a stranger cannot add photos",
			userID:     strangerID.String(),
			owns:       false,
			body:       `{"photos":[{"size_bytes":1024}]}`,
			wantStatus: fiber.StatusNotFound,
			wantCode:   "event_not_found",
		},
		{
			name:       "an empty batch is refused",
			userID:     owner,
			owns:       true,
			body:       `{"photos":[]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a body with no photos is refused",
			userID:     owner,
			owns:       true,
			body:       `{}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a batch larger than the maximum is refused",
			userID:     owner,
			owns:       true,
			body:       `{"photos":[{"size_bytes":1},{"size_bytes":2},{"size_bytes":3},{"size_bytes":4}]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a size above the maximum is refused",
			userID:     owner,
			owns:       true,
			body:       `{"photos":[{"size_bytes":1048577}]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
		{
			name:       "a size of zero is refused",
			userID:     owner,
			owns:       true,
			body:       `{"photos":[{"size_bytes":0}]}`,
			wantStatus: fiber.StatusBadRequest,
			wantCode:   "validation_error",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, test.userID)
			fixture.events.owns = test.owns

			response := send(t, fixture.app, http.MethodPost, "/events/"+eventID.String()+"/uploads", test.body)

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if test.wantStatus != fiber.StatusCreated {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				if len(fixture.photos.batches) != 0 {
					t.Fatalf("a refused batch still created %d rows", len(fixture.photos.batches))
				}
				return
			}

			var batch service.UploadBatch
			decodeResponse(t, response, &batch)

			if len(batch.Uploads) != test.wantUploads {
				t.Fatalf("uploads = %d, want %d", len(batch.Uploads), test.wantUploads)
			}
			if batch.BatchID == uuid.Nil || batch.EventID != eventID {
				t.Errorf("batch id = %s, event id = %s, want a batch id and %s", batch.BatchID, batch.EventID, eventID)
			}

			// The size the client declared is the size signed into the URL: a
			// presigned PUT accepts exactly that many bytes, so anything else
			// makes every upload fail at the storage service.
			if !reflect.DeepEqual(fixture.blobs.presignedSizes, test.wantSizes) {
				t.Errorf("presigned sizes = %v, want %v", fixture.blobs.presignedSizes, test.wantSizes)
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

			if len(fixture.photos.batches) != 1 {
				t.Fatalf("batches = %d, want the whole batch in one statement", len(fixture.photos.batches))
			}
			for _, photo := range fixture.photos.batches[0] {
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

func TestCompleteUpload(t *testing.T) {
	eventID := uuid.New()
	otherEventID := uuid.New()
	photoID := uuid.New()
	objectKey := fmt.Sprintf("events/%s/%s.jpg", eventID, photoID)
	owner := callerID.String()

	tests := []struct {
		name          string
		userID        string
		owns          bool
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
			name:       "a stranger cannot confirm an upload",
			userID:     strangerID.String(),
			owns:       false,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
			statSize:   1024,
			prefix:     pngSignature,
			wantStatus: fiber.StatusNotFound,
			wantCode:   "event_not_found",
		},
		{
			name:       "a photo of another event is not found",
			userID:     owner,
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: otherEventID, Bucket: "test-bucket", ObjectKey: fmt.Sprintf("events/%s/%s.jpg", otherEventID, photoID)},
			statSize:   1024,
			prefix:     pngSignature,
			wantStatus: fiber.StatusNotFound,
			wantCode:   "photo_not_found",
		},
		{
			name:       "an oversized object is rejected and deleted",
			userID:     owner,
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:                 true,
			photo:                &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
			statErr:    errors.New("connection refused"),
			prefix:     pngSignature,
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			name:       "storage refuses the format read",
			userID:     owner,
			owns:       true,
			photo:      &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:         true,
			photo:        &models.Photo{ID: photoID, EventID: eventID, Bucket: "test-bucket", ObjectKey: objectKey},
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
			owns:       true,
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
			fixture := newEventsFixture(t, test.userID)
			fixture.events.owns = test.owns
			fixture.photos.photo = test.photo
			fixture.blobs.statSize = test.statSize
			fixture.blobs.statErr = test.statErr
			fixture.blobs.prefix = test.prefix
			fixture.blobs.prefixErr = test.prefixErr
			fixture.blobs.deleteErr = test.deleteErr
			fixture.photos.thumbnailErr = test.thumbnailErr
			if test.thumbnailSize > 0 {
				fixture.blobs.statSizeOnCall = func(call int) (int64, bool) {
					if call == 1 {
						return test.statSize, true
					}
					return test.thumbnailSize, true
				}
			}
			fixture.photos.uploadErr = test.uploadErr
			fixture.jobs.err = test.publishErr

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
					if len(fixture.jobs.publish) != 1 {
						t.Fatalf("published %d jobs, want 1", len(fixture.jobs.publish))
					}
					job := fixture.jobs.publish[0]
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
					if len(fixture.jobs.publish) == 0 {
						t.Error("nothing was published, so this case proves nothing about a failed publish")
					}
					if len(fixture.photos.queued) != 0 {
						t.Errorf("a failed publish still marked the photo queued: %v", fixture.photos.queued)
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
				if !reflect.DeepEqual(fixture.blobs.deleted, want) {
					t.Errorf("deleted = %v, want %v", fixture.blobs.deleted, want)
				}
				if reason := fixture.photos.failed[photoID]; reason != test.wantReason {
					t.Errorf("failure code = %q, want %q", reason, test.wantReason)
				}
				return
			}

			// An accepted upload that still removes something: the oversized
			// thumbnail went, and the row must not name it afterwards.
			if test.wantThumbnailDropped {
				want := []string{fmt.Sprintf("events/%s/thumbnails/%s.jpg", test.photo.EventID, test.photo.ID)}
				if !reflect.DeepEqual(fixture.blobs.deleted, want) {
					t.Errorf("deleted = %v, want %v", fixture.blobs.deleted, want)
				}
				if key := fixture.photos.photo.ThumbnailKey; key != "" {
					t.Errorf("an oversized thumbnail was recorded as %q", key)
				}
				return
			}

			// Every object-store lookup from the request path is bounded, the
			// thumbnail's included. That one used to inherit the request's own
			// thirty seconds rather than this call's fifteen, so a stalled bucket
			// cost the whole request.
			if fixture.blobs.statCalls > 0 && !fixture.blobs.statHadDeadline {
				t.Error("an object-store lookup from the request path carried no deadline of its own")
			}

			if len(fixture.blobs.deleted) != 0 {
				t.Errorf("an accepted upload deleted %v", fixture.blobs.deleted)
			}

			switch {
			case !test.owns:
				// The ownership check runs before the photo is read, so a
				// stranger never learns whether the id exists at all.
				if len(fixture.photos.finds) != 0 {
					t.Errorf("a stranger's request read %d photos", len(fixture.photos.finds))
				}
			case test.wantStatus == fiber.StatusOK:
				if !reflect.DeepEqual(fixture.photos.uploaded, []uuid.UUID{photoID}) {
					t.Errorf("uploaded = %v, want [%s]", fixture.photos.uploaded, photoID)
				}
			}

			if len(fixture.photos.failed) != 0 {
				t.Errorf("a photo was marked failed %v without being rejected", fixture.photos.failed)
			}
			// A *rejected* upload must not be recorded as uploaded. Keyed on
			// wantDelete rather than on the status, because not every non-200 is
			// a rejection: a failure after the bytes validated — the thumbnail
			// could not be recorded, say — leaves a photo that really is
			// uploaded, and marking it is correct.
			if test.wantDelete && len(fixture.photos.uploaded) != 0 {
				t.Errorf("a rejected upload marked %v uploaded", fixture.photos.uploaded)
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
		{name: "mine=true narrows the listing to the caller", target: "?mine=true", wantFilter: true, wantCount: 2},
		{name: "an absent mine lists the whole event", target: "", wantFilter: false, wantCount: 7},
		{name: "mine=false lists the whole event", target: "?mine=false", wantFilter: false, wantCount: 7},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newEventsFixture(t, callerID.String())
			fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation", PhotoCount: 7}
			fixture.photos.list = []models.Photo{photo}
			fixture.photos.count = test.wantCount

			response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos"+test.target, "")

			if response.StatusCode != fiber.StatusOK {
				t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
			}

			if test.wantFilter {
				if fixture.photos.userFilter == nil {
					t.Fatal("mine=true passed no user filter, so the listing is not scoped to the caller")
				}
				if *fixture.photos.userFilter != callerID {
					t.Errorf("user filter = %s, want %s", *fixture.photos.userFilter, callerID)
				}
			} else if fixture.photos.userFilter != nil {
				t.Errorf("the listing was filtered by %s, want every photo", *fixture.photos.userFilter)
			}

			// The total has to be counted over the same filter the page used.
			// Reporting the event's photo count here would tell a client paging
			// `mine` that there are more of its photos to fetch, and leave it
			// walking pages that never fill.
			if fixture.photos.countCalls == 0 {
				t.Fatal("the listing reported a total without counting anything")
			}
			if test.wantFilter {
				if fixture.photos.countUserFilter == nil || *fixture.photos.countUserFilter != callerID {
					t.Error("the total was not counted over the same user filter as the page")
				}
			} else if fixture.photos.countUserFilter != nil {
				t.Errorf("the total was counted over user %s, want the whole event", *fixture.photos.countUserFilter)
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
		f.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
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

		since := fixture.photos.changedSince
		if since.After(before) || since.Before(before.Add(-6*time.Minute)) {
			t.Errorf("since = %s, want a window of minutes before %s", since, before)
		}
		if fixture.photos.changedLimit != 50 {
			t.Errorf("limit = %d, want the default page size 50", fixture.photos.changedLimit)
		}
	})

	t.Run("an event that does not exist is not a short window", func(t *testing.T) {
		// Without reading the event first, this route answers 200 with an empty
		// list forever, and a client polling a deleted event waits for progress
		// on something that is gone. Every other route naming an event answers
		// 404 for a missing one.
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.event = nil

		response := send(t, fixture.app, http.MethodGet, "/events/"+eventID.String()+"/photos/stale", "")

		if response.StatusCode != fiber.StatusNotFound {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusNotFound)
		}
		if code := errorBody(t, response).Error; code != "event_not_found" {
			t.Fatalf("error code = %q, want event_not_found", code)
		}
		if fixture.photos.changedLimit != 0 {
			t.Error("a missing event still queried its photos")
		}
	})

	t.Run("a listing that fails is an internal error", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
		fixture.photos.listErr = errors.New("connection refused")
		fixture.photos.changedErr = errors.New("connection refused")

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
		fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
		photo := models.Photo{ID: uuid.New(), EventID: eventID, ObjectKey: "events/x/a.jpg"}
		fixture.photos.list = []models.Photo{photo}
		fixture.photos.changed = []models.Photo{photo}
		fixture.blobs.presignErr = errors.New("no credentials")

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
		if !fixture.photos.changedSince.IsZero() {
			t.Errorf("the listing was queried with %s, want no query at all", fixture.photos.changedSince)
		}
	})
}

func TestDeleteEvent(t *testing.T) {
	eventID := uuid.New()
	keys := []string{"events/" + eventID.String() + "/a.jpg", "events/" + eventID.String() + "/b.jpg"}

	tests := []struct {
		name        string
		userID      string
		owns        bool
		deleteErr   error
		keysErr     error
		wantStatus  int
		wantCode    string
		wantDeleted bool
	}{
		{
			name:        "an owner deletes the event and its objects",
			userID:      callerID.String(),
			owns:        true,
			wantStatus:  fiber.StatusNoContent,
			wantDeleted: true,
		},
		{
			name:       "a stranger cannot delete an event",
			userID:     strangerID.String(),
			owns:       false,
			wantStatus: fiber.StatusNotFound,
			wantCode:   "event_not_found",
		},
		{
			// The keys are read before the rows go, because afterwards nothing
			// names them. A failure there has to stop the delete rather than
			// leave objects no row points at.
			name:       "the object list cannot be read",
			userID:     callerID.String(),
			owns:       true,
			keysErr:    errors.New("connection refused"),
			wantStatus: fiber.StatusInternalServerError,
			wantCode:   "internal_error",
		},
		{
			name:      "a storage failure does not resurrect the event",
			userID:    callerID.String(),
			owns:      true,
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
			fixture := newEventsFixture(t, test.userID)
			fixture.events.owns = test.owns
			fixture.events.keys = keys
			fixture.events.keysErr = test.keysErr
			fixture.blobs.deleteErr = test.deleteErr

			response := send(t, fixture.app, http.MethodDelete, "/events/"+eventID.String(), "")

			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}

			if !test.wantDeleted {
				if code := errorBody(t, response).Error; code != test.wantCode {
					t.Fatalf("error code = %q, want %q", code, test.wantCode)
				}
				if len(fixture.events.deletedIDs) != 0 || len(fixture.blobs.deleted) != 0 {
					t.Fatalf("a refused delete removed rows %v and objects %v", fixture.events.deletedIDs, fixture.blobs.deleted)
				}
				return
			}
			_ = response.Body.Close()

			if !reflect.DeepEqual(fixture.events.deletedIDs, []uuid.UUID{eventID}) {
				t.Errorf("deleted ids = %v, want [%s]", fixture.events.deletedIDs, eventID)
			}
			if !reflect.DeepEqual(fixture.blobs.deleted, keys) {
				t.Errorf("deleted objects = %v, want %v", fixture.blobs.deleted, keys)
			}

			// From the bucket each photo was stored against, not the configured
			// one. The two differ here on purpose: reading configuration would
			// delete from wherever it points today, which is not where the peer
			// was told to fetch the objects from.
			if got := fixture.blobs.deletedFrom[photoBucket]; !reflect.DeepEqual(got, keys) {
				t.Errorf("deleted from %q: %v, want %v", photoBucket, got, keys)
			}
			if got := fixture.blobs.deletedFrom[eventsSettings().Bucket]; len(got) != 0 {
				t.Errorf("deleted from the configured bucket %q: %v — the objects live in the photo's own", eventsSettings().Bucket, got)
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
	fixture.events.owns = true
	fixture.photos.photo = &models.Photo{
		ID: photoID, EventID: eventID, Bucket: "test-bucket",
		ObjectKey: fmt.Sprintf("events/%s/%s.jpg", eventID, photoID),
		Status:    models.PhotoStatusQueued,
	}
	fixture.blobs.statSize = 1024
	fixture.blobs.prefix = pngSignature
	fixture.photos.uploadErr = interfaces.ErrIllegalTransition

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
		fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}

		response := send(t, fixture.app, http.MethodGet,
			"/events/"+eventID.String()+"/photos/stale?after="+cursor.String(), "")

		if response.StatusCode != fiber.StatusOK {
			t.Fatalf("status = %d, want %d", response.StatusCode, fiber.StatusOK)
		}
		_ = response.Body.Close()

		if fixture.photos.changedAfter != cursor {
			t.Errorf("the repository was given cursor %s, want %s", fixture.photos.changedAfter, cursor)
		}
	})

	t.Run("the next cursor is the last photo of the page", func(t *testing.T) {
		fixture := newEventsFixture(t, callerID.String())
		fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}
		fixture.photos.changed = []models.Photo{{
			ID: last, EventID: eventID, ObjectKey: "events/x/a.jpg",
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
		fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}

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
		fixture.events.event = &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation"}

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
	}{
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
			fixture.events.list = []models.Event{first, second}
			fixture.events.total = 2
			fixture.events.listErr = test.listErr
			fixture.events.countErr = test.countErr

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
			if fixture.events.lastListLim != test.wantLimit || fixture.events.lastListOff != test.wantOffset {
				t.Errorf("the repository was asked for limit=%d offset=%d, want %d/%d",
					fixture.events.lastListLim, fixture.events.lastListOff, test.wantLimit, test.wantOffset)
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
			name:       "an event any authenticated caller may read",
			event:      &models.Event{ID: eventID, OwnerID: strangerID, Name: "Convocation", PhotoCount: 7},
			wantStatus: fiber.StatusOK,
		},
		{
			// The owner is not the caller, and it is still readable: an event is
			// viewable by anyone signed in, and only its owner may change it.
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
			fixture.events.event = test.event
			fixture.events.findErr = test.findErr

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
