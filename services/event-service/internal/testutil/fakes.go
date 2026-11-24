// Package testutil holds the hand-written stand-ins the event service's tests
// drive it through, and the rest of what more than one test package needs to
// drive them.
//
// They live in a package of their own rather than beside whichever test happens
// to declare them, because two packages need the same ones: the handler tests
// and the service tests both build a service over these fakes, and a copy in
// each would only ever have to agree with itself. Every fake implements a
// contract from internal/interfaces, and the compile-time assertions carried
// over with them are what keep a fake honest when one of those contracts grows
// a method.
//
// The helpers with no interface behind them are here for the same reason: the
// real router over these fakes (Router), the document a stub key endpoint
// publishes (JWKS), a listener that hangs up (DeadAddr), and the environment
// check a suite that needs the compose stack opens with (Missing).
package testutil

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/contract"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/service"

	"github.com/google/uuid"
)

// The fakes below are hand-written. They record the calls that matter to an
// assertion and return whatever the test configured, which is all these routes
// need — and the compile-time assertions keep a fake honest when an interface
// grows a method.
var (
	_ interfaces.EventRepository           = (*FakeEvents)(nil)
	_ interfaces.PhotoRepository           = (*FakePhotos)(nil)
	_ interfaces.PhotoFaceRepository       = (*FakeFaces)(nil)
	_ interfaces.ProcessedResultRepository = (*FakeResults)(nil)
	_ interfaces.Blobs                     = (*FakeBlobs)(nil)
	_ interfaces.JobPublisher              = (*FakeJobs)(nil)
)

// FakeJobs records what was published, so a test can assert the message rather
// than only that something was sent.
type FakeJobs struct {
	Err error
	// errOnCall fails a chosen attempt by its 1-based number, so a test can fail
	// one photo in a sweep without failing the rest.
	ErrOnCall func(attempt int) error
	// onPublish runs on the goroutine that published, which is how a test
	// observes a background sweeper without reading the slice it appends to.
	OnPublish func()
	Published []contract.Job
}

func (f *FakeJobs) PublishJob(_ context.Context, job contract.Job) error {
	if f.OnPublish != nil {
		f.OnPublish()
	}
	f.Published = append(f.Published, job)

	if f.ErrOnCall != nil {
		if err := f.ErrOnCall(len(f.Published)); err != nil {
			return err
		}
	}
	return f.Err
}

// FakeFaces records both writes a photo's matches take: the replace a result
// asks for, and the single match a retroactive scan adds.
//
// They are recorded apart, each with its own error and call count, because which
// one the service chose is the behaviour under test: a presence that reached
// ReplaceMatches would erase the result's rows, and a result that reached
// AddMatch would leave every user it no longer reported matched.
type FakeFaces struct {
	ReplaceErr     error
	ReplaceCalls   int
	ReplacePhotoID uuid.UUID
	ReplaceEventID uuid.UUID
	Replaced       []models.Match

	AddErr     error
	AddCalls   int
	AddPhotoID uuid.UUID
	AddEventID uuid.UUID
	Added      []models.Match
}

func (f *FakeFaces) ReplaceMatches(_ context.Context, photoID, eventID uuid.UUID, matches []models.Match) error {
	f.ReplaceCalls++
	f.ReplacePhotoID = photoID
	f.ReplaceEventID = eventID
	if f.ReplaceErr != nil {
		return f.ReplaceErr
	}
	f.Replaced = matches
	return nil
}

func (f *FakeFaces) AddMatch(_ context.Context, photoID, eventID uuid.UUID, match models.Match) error {
	f.AddCalls++
	f.AddPhotoID = photoID
	f.AddEventID = eventID
	if f.AddErr != nil {
		return f.AddErr
	}
	// One per call rather than only the last, because a redelivery is a case
	// these tests cover: two calls for one pair is a fact about the run, and a
	// field that remembered the second would hide it.
	f.Added = append(f.Added, match)
	return nil
}

// LedgerRow is one row of the delivery ledger as this fake holds it, carrying
// the two columns its decisions read: the peer's processed_at for the key, and
// whether the outcome behind that claim reached the database.
//
// Applied is a marker rather than the applied_at the table stores, because
// null-ness is the whole of what anything asks of that column — nothing reads
// the moment it holds.
type LedgerRow struct {
	ProcessedAt time.Time
	Applied     bool
}

// FakeResults is the delivery ledger: it keeps one timestamp per job key, which
// is exactly the rule the real one enforces in SQL.
type FakeResults struct {
	// Ledger is the table, keyed the way the table is: one row per job key. A
	// test seeds it to put a claim in front of the code under test; a delivery
	// writes it.
	//
	// A row per key rather than one for the whole fake, because that identity is
	// the ledger's core guarantee: a result for a key nothing holds lands
	// whatever the other keys have recorded. One shared row refused the second
	// key's first delivery whenever the first key had been applied, which is a
	// refusal Postgres never makes.
	Ledger    map[string]LedgerRow
	RecordErr error
	MarkErr   error
	Applied   []string
	Recorded  []string
}

func (f *FakeResults) MarkApplied(_ context.Context, jobKey string) error {
	if f.MarkErr != nil {
		return f.MarkErr
	}
	f.Applied = append(f.Applied, jobKey)
	// The marker is written with the write, exactly as the SQL does it: a claim
	// that has been applied is not one a redelivery may take again. A double that
	// left it unset would admit a delivery the database refuses, and would prove a
	// rule the real ledger does not have.
	//
	// Written on the key's own row, because the marker belongs to a claim rather
	// than to the ledger: one shared flag marked every other key's claim applied
	// along with this one. A key with no row is left alone, which is what the
	// UPDATE is when its WHERE matches nothing.
	if row, held := f.Ledger[jobKey]; held {
		row.Applied = true
		f.Ledger[jobKey] = row
	}
	return nil
}

func (f *FakeResults) Record(_ context.Context, jobKey string, _ uuid.UUID, processedAt time.Time) (bool, error) {
	if f.RecordErr != nil {
		return false, f.RecordErr
	}
	// The rule the repository enforces in SQL, restated — and it has to stay
	// restated correctly, because nothing else checks it: the repository's own
	// guard runs in Postgres and these tests never reach a database.
	//
	// A write lands when the result is newer than the row's, or when the row was
	// claimed and never applied. That second branch is what makes a crashed
	// attempt retryable, and it applies only to a result that is not *older* than
	// the claim — otherwise a redelivered older result would take the unapplied
	// claim and overwrite a newer one's work.
	//
	// Read from the key's own row, as the guard reads the row it conflicted with,
	// and only there: the guard hangs off the conflict, so a key with no row at
	// all has nothing to be refused by and its first delivery always lands.
	if row, held := f.Ledger[jobKey]; held {
		newer := processedAt.After(row.ProcessedAt)
		retryOfClaim := !row.Applied && !processedAt.Before(row.ProcessedAt)
		if !newer && !retryOfClaim {
			return false, nil
		}
	}

	if f.Ledger == nil {
		f.Ledger = map[string]LedgerRow{}
	}
	// A fresh claim is unapplied, so a redelivery of it lands again — which is
	// what makes a crashed attempt retryable rather than mistaken for a
	// finished one.
	f.Ledger[jobKey] = LedgerRow{ProcessedAt: processedAt}
	f.Recorded = append(f.Recorded, jobKey)
	return true, nil
}

// orEmpty keeps a listing's success path non-nil, which the real repository's
// always is: each of its List methods allocates the slice before it queries, so
// a page with no rows comes back as an empty slice rather than nil. The
// difference is not cosmetic here — the handler hands the rows to a response
// field tagged `json:"events"` or `json:"photos"`, and nil marshals to null
// where an empty slice marshals to [] — so a test asserting over a fake that
// returned nil would pin a body the service never sends.
func orEmpty[T any](rows []T) []T {
	if rows == nil {
		return []T{}
	}
	return rows
}

type FakeEvents struct {
	CreateErr error
	FindErr   error
	Event     *models.Event
	// Events is the table this fake answers a read from, keyed the way the real
	// one is: by id. Event is the row a test that holds exactly one writes, and
	// it is resolved under its own id — one row means one id answers, not that
	// every id does.
	Events     map[uuid.UUID]models.Event
	ListErr    error
	CountErr   error
	ChangedErr error
	Listed     []models.Event
	Total      int64
	Keys       []string
	KeysErr    error
	DeleteErr  error
	// CoverObjects is the cover_objects table, keyed by id. CoverUploadTTLs records
	// the lifetime each upload was created with, and DueLimits the bound each sweep
	// asked for.
	CoverObjects    map[uuid.UUID]models.CoverObject
	CoverUploadTTLs []time.Duration
	DueLimits       []int
	// CoverRowErr fails every statement on cover_objects outside the promotion, and
	// PromoteErr fails the promotion. Promotions records those that committed.
	CoverRowErr error
	PromoteErr  error
	// DeferErr fails holding a row back after a failed delete.
	DeferErr   error
	Promotions []uuid.UUID
	// OnListDue runs at the start of each sweep, on the sweeper's goroutine.
	OnListDue func()
	// OnFindCoverUpload runs before an upload is looked up, which is how a test
	// lands another request between a completion's two reads.
	OnFindCoverUpload func()

	Created     []*models.Event
	DeletedIDs  []uuid.UUID
	LastListLim int
	LastListOff int
	// The name filter each read was asked for, recorded for the same reason as
	// the visibility filter below: this fake holds a number, not rows to search.
	LastListQuery  string
	LastCountQuery string

	// What each read was asked to narrow to, recorded rather than applied.
	//
	// Recorded because this fake holds one event and no face rows, so it has
	// nothing to filter by — and applied would be worse than recorded, since a
	// fake that invented an answer would let a scoping test pass without the
	// service having scoped anything. The query that actually honours the filter
	// is proven against Postgres in the integration tier, which is the only place
	// a join over photo_faces can be proven at all.
	//
	// Separate fields per read, because List calls the repository twice — once
	// for the page and once for the total — and one field would only remember the
	// second.
	LastFindVisibleTo  *uuid.UUID
	LastListVisibleTo  *uuid.UUID
	LastCountVisibleTo *uuid.UUID

	// ExistsCalls counts the cheap existence probes, so a test can pin that a
	// path asking only "is this event there?" asked that rather than reading the
	// row — which, against the real repository, aggregates every photo the event
	// holds before answering.
	ExistsCalls int
	// LastExistsID is the id the last probe named. Recorded because the count
	// alone cannot tell "asked about this event" from "asked about some other
	// id" — the real query is `WHERE id = ?`, so a caller that passed the wrong
	// one would still be probing.
	LastExistsID uuid.UUID
}

func (f *FakeEvents) Create(_ context.Context, event *models.Event) error {
	f.Created = append(f.Created, event)
	return f.CreateErr
}

// row resolves the event a read names, and only an event it names. The id is
// compared, as the real query's `WHERE id = ?` compares it, rather than
// answered from "do I hold any event at all": answering the latter made every
// read succeed whatever it named, so a caller that passed the wrong id — or an
// event that had been deleted — read as present, and a test could not tell the
// two apart.
func (f *FakeEvents) row(id uuid.UUID) (models.Event, bool) {
	if event, held := f.Events[id]; held {
		return event, true
	}
	if f.Event != nil && f.Event.ID == id {
		return *f.Event, true
	}
	return models.Event{}, false
}

func (f *FakeEvents) FindByID(_ context.Context, id uuid.UUID, visibleTo *uuid.UUID) (*models.Event, error) {
	f.LastFindVisibleTo = visibleTo
	if f.FindErr != nil {
		return nil, f.FindErr
	}
	event, held := f.row(id)
	if !held {
		return nil, interfaces.ErrEventNotFound
	}
	return &event, nil
}

// Exists answers the same question FindByID answers by succeeding: both resolve
// the row by id, so "is it there" and "does FindByID return it" are the same
// fact, and a test that configured the event has configured both. See row for
// what the comparison buys.
func (f *FakeEvents) Exists(_ context.Context, id uuid.UUID) (bool, error) {
	f.ExistsCalls++
	f.LastExistsID = id
	if f.FindErr != nil {
		return false, f.FindErr
	}
	_, held := f.row(id)
	return held, nil
}

func (f *FakeEvents) List(_ context.Context, query string, limit, offset int, visibleTo *uuid.UUID) ([]models.Event, error) {
	f.LastListLim, f.LastListOff = limit, offset
	f.LastListQuery = query
	f.LastListVisibleTo = visibleTo
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	return orEmpty(f.Listed), nil
}

// Count returns the total a test configured, unfiltered.
//
// The real one counts the rows the same filters as List would return, and this
// does not: it holds a number rather than the rows, so there is nothing here to
// narrow. A test that wants a filtered total states that total, and reads back
// what it asked for through LastListLim/LastListOff — the listing tests do
// exactly that to prove the page and the total were given the same window.
func (f *FakeEvents) Count(_ context.Context, query string, visibleTo *uuid.UUID) (int64, error) {
	f.LastCountVisibleTo = visibleTo
	f.LastCountQuery = query
	// Its own error field, so a test can fail the count without failing the
	// page — the listing reads one and then the other, and only a separate
	// failure tells the two paths apart.
	if f.CountErr != nil {
		return 0, f.CountErr
	}
	if f.ListErr != nil {
		return 0, f.ListErr
	}
	return f.Total, nil
}

func (f *FakeEvents) Delete(_ context.Context, id uuid.UUID, retention time.Duration) (interfaces.ObjectRef, error) {
	f.DeletedIDs = append(f.DeletedIDs, id)
	if f.DeleteErr != nil {
		return interfaces.ObjectRef{}, f.DeleteErr
	}
	event, held := f.row(id)
	if !held {
		return interfaces.ObjectRef{}, interfaces.ErrEventNotFound
	}
	delete(f.Events, id)
	if f.Event != nil && f.Event.ID == id {
		f.Event = nil
	}
	if event.CoverKey != "" {
		f.PutCoverObject(models.CoverObject{
			ID: uuid.New(), EventID: id, Bucket: event.CoverBucket, ObjectKey: event.CoverKey,
			DeleteAfter: time.Now().Add(retention),
		})
	}
	return interfaces.ObjectRef{Bucket: event.CoverBucket, Key: event.CoverKey}, nil
}

// CreateCoverUpload stores the row with the lifetime applied to this process's
// clock, where the real insert uses the database's.
func (f *FakeEvents) CreateCoverUpload(_ context.Context, upload models.CoverObject, ttl time.Duration) error {
	if f.CoverRowErr != nil {
		return f.CoverRowErr
	}
	f.CoverUploadTTLs = append(f.CoverUploadTTLs, ttl)
	upload.DeleteAfter = time.Now().Add(ttl)
	f.PutCoverObject(upload)
	return nil
}

// PutCoverObject stores a row as it is given, which is how a test seeds one.
func (f *FakeEvents) PutCoverObject(row models.CoverObject) {
	if f.CoverObjects == nil {
		f.CoverObjects = map[uuid.UUID]models.CoverObject{}
	}
	f.CoverObjects[row.ID] = row
}

// pendingCover applies the WHERE every read of an upload shares: this id, this
// event, and not yet due.
func (f *FakeEvents) pendingCover(eventID, uploadID uuid.UUID) (models.CoverObject, bool) {
	row, held := f.CoverObjects[uploadID]
	return row, held && row.EventID == eventID && row.DeleteAfter.After(time.Now())
}

func (f *FakeEvents) FindCoverUpload(_ context.Context, eventID, uploadID uuid.UUID) (*models.CoverObject, error) {
	if f.OnFindCoverUpload != nil {
		f.OnFindCoverUpload()
	}
	if f.CoverRowErr != nil {
		return nil, f.CoverRowErr
	}
	row, held := f.pendingCover(eventID, uploadID)
	if !held {
		return nil, interfaces.ErrCoverUploadNotFound
	}
	return &row, nil
}

func (f *FakeEvents) RefuseCoverUpload(_ context.Context, eventID, uploadID uuid.UUID) error {
	if f.CoverRowErr != nil {
		return f.CoverRowErr
	}
	if row, held := f.pendingCover(eventID, uploadID); held {
		delete(f.CoverObjects, uploadID)
		row.ID = uuid.New()
		f.PutCoverObject(row)
	}
	return nil
}

// PromoteCover restates the repository's transaction, in the same order.
func (f *FakeEvents) PromoteCover(_ context.Context, eventID, uploadID uuid.UUID, retention time.Duration) error {
	if f.PromoteErr != nil {
		return f.PromoteErr
	}
	event, held := f.row(eventID)
	if !held {
		return interfaces.ErrEventNotFound
	}
	if event.CoverKey == objectkey.Cover(eventID, uploadID) {
		return nil
	}
	upload, held := f.pendingCover(eventID, uploadID)
	if !held {
		return interfaces.ErrCoverUploadNotFound
	}

	previousBucket, previousKey := event.CoverBucket, event.CoverKey
	event.CoverBucket, event.CoverKey = upload.Bucket, upload.ObjectKey
	if _, inTable := f.Events[eventID]; inTable {
		f.Events[eventID] = event
	}
	if f.Event != nil && f.Event.ID == eventID {
		*f.Event = event
	}
	delete(f.CoverObjects, uploadID)
	if previousKey != "" {
		f.PutCoverObject(models.CoverObject{
			ID: uuid.New(), EventID: eventID, Bucket: previousBucket, ObjectKey: previousKey,
			DeleteAfter: time.Now().Add(retention),
		})
	}
	f.Promotions = append(f.Promotions, uploadID)
	return nil
}

func (f *FakeEvents) ListDueCoverObjects(_ context.Context, limit int) ([]models.CoverObject, error) {
	if f.OnListDue != nil {
		f.OnListDue()
	}
	f.DueLimits = append(f.DueLimits, limit)
	if f.CoverRowErr != nil {
		return nil, f.CoverRowErr
	}
	due := make([]models.CoverObject, 0, len(f.CoverObjects))
	for _, row := range f.CoverObjects {
		heldBack := row.RetryAfter != nil && row.RetryAfter.After(time.Now())
		if !row.DeleteAfter.After(time.Now()) && !heldBack {
			due = append(due, row)
		}
	}
	queuedAt := func(row models.CoverObject) time.Time {
		if row.RetryAfter != nil {
			return *row.RetryAfter
		}
		return row.DeleteAfter
	}
	slices.SortFunc(due, func(a, b models.CoverObject) int { return queuedAt(a).Compare(queuedAt(b)) })
	return due[:min(limit, len(due))], nil
}

func (f *FakeEvents) DeferCoverObject(ctx context.Context, id uuid.UUID, delay time.Duration) error {
	if f.DeferErr != nil {
		return f.DeferErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if row, held := f.CoverObjects[id]; held {
		retry := time.Now().Add(delay)
		row.RetryAfter = &retry
		f.PutCoverObject(row)
	}
	return nil
}

func (f *FakeEvents) CheckDueCoverObject(_ context.Context, id uuid.UUID) (bool, bool, error) {
	if f.CoverRowErr != nil {
		return false, false, f.CoverRowErr
	}
	row, held := f.CoverObjects[id]
	if !held || row.DeleteAfter.After(time.Now()) {
		return false, false, nil
	}
	if f.Event != nil && f.Event.CoverKey == row.ObjectKey {
		return true, true, nil
	}
	for _, event := range f.Events {
		if event.CoverKey == row.ObjectKey {
			return true, true, nil
		}
	}
	return true, false, nil
}

func (f *FakeEvents) DeleteCoverObject(_ context.Context, id uuid.UUID) error {
	if f.CoverRowErr != nil {
		return f.CoverRowErr
	}
	delete(f.CoverObjects, id)
	return nil
}

func (f *FakeEvents) ListObjectKeys(_ context.Context, _ uuid.UUID) ([]interfaces.ObjectRef, error) {
	if f.KeysErr != nil {
		return nil, f.KeysErr
	}

	// Deliberately not the bucket `eventsSettings` configures. The delete must
	// use the bucket each photo was stored against, and returning the configured
	// one here would make that indistinguishable from reading configuration.
	refs := make([]interfaces.ObjectRef, 0, len(f.Keys))
	for _, key := range f.Keys {
		refs = append(refs, interfaces.ObjectRef{Bucket: PhotoBucket, Key: key})
	}
	return refs, nil
}

type FakePhotos struct {
	BatchErr error
	FindErr  error
	// HashesErr fails FindByHashes.
	HashesErr error
	Photo     *models.Photo
	// Photos is the table this fake answers a lookup from, keyed the way the
	// real one is: by id, with the job key a column on the row. Photo is the row
	// a test that holds exactly one writes, and it is resolved under its own id
	// and its own job key — one row means one of each answers, not that anything
	// does.
	Photos     map[uuid.UUID]models.Photo
	ListErr    error
	ChangedErr error
	Listed     []models.Photo
	Changed    []models.Photo
	MarkErr    error
	UploadErr  error

	Batches         [][]models.Photo
	Finds           []uuid.UUID
	Count           int64
	CountErr        error
	CountCalls      int
	CountUserFilter *uuid.UUID
	UserFilter      *uuid.UUID
	LastListLim     int
	LastListOff     int
	ChangedSince    time.Time
	ChangedAfter    uuid.UUID
	ChangedLimit    int
	Uploaded        []uuid.UUID
	Failed          map[uuid.UUID]string
	Completed       []uuid.UUID
	FacesDetected   int
	Queued          []uuid.UUID
	// Touched is every TouchPending call, in order. BeforeTouch runs as one
	// starts, so a test can land a sweep's claim between the lookup and the touch.
	Touched     []uuid.UUID
	BeforeTouch func()
	// AfterStaleClaim runs after FailStalePending wins, so a test can end the
	// sweep's pass between the claim and the deletes.
	AfterStaleClaim func()
	// StaleClaimErr fails FailStalePending for chosen rows, so one claim can fail
	// while the rest of the sweep goes on.
	StaleClaimErr map[uuid.UUID]error
	ThumbnailErr  error
	Thumbnails    map[uuid.UUID]string

	// the reconciler's work queue
	Stale            []models.Photo
	StaleErr         error
	StaleStatuses    []models.PhotoStatus
	StaleCutoff      time.Time
	StaleHadDeadline bool
	// StaleCalls counts the sweeps that asked, which is the only trace a pass
	// that starts on a cancelled context leaves. It lists, fails its own
	// per-photo ctx check before the first photo, and queues nothing — so what a
	// test can observe about a pass it should not have started is that this
	// query ran at all.
	//
	// Atomic because the sweeper writes it on its own goroutine and the test that
	// reads it is on another. The join between them is what makes a plain int
	// correct today, and a counter that is only safe while every reader remembers
	// to join is a race waiting for the next test to be written beside this one.
	StaleCalls atomic.Int32
}

// CountByEvent returns the total a test configured, without applying the filter
// it was handed.
//
// The real query counts one event's rows and, when userID is set, only those the
// user appears in — which needs the photo_faces join, and this fake models no
// face rows. What it does instead is record what it was asked (CountCalls and
// CountUserFilter), so a test can assert the filter reached the repository even
// though the number did not depend on it.
func (f *FakePhotos) CountByEvent(_ context.Context, _ uuid.UUID, userID *uuid.UUID) (int64, error) {
	if f.CountErr != nil {
		return 0, f.CountErr
	}
	f.CountCalls++
	f.CountUserFilter = userID
	return f.Count, nil
}

func (f *FakePhotos) CreateBatch(_ context.Context, photos []models.Photo) error {
	if f.BatchErr != nil {
		return f.BatchErr
	}
	batch := make([]models.Photo, len(photos))
	copy(batch, photos)
	f.Batches = append(f.Batches, batch)
	return nil
}

// row resolves the photo a lookup by id names, and only a photo it names: a
// fake that answered the row it held whatever it was asked made a caller
// reading a photo back under the wrong id indistinguishable from one reading
// the right one, and a row that had been deleted indistinguishable from one
// that was there.
func (f *FakePhotos) row(id uuid.UUID) (models.Photo, bool) {
	if photo, held := f.Photos[id]; held {
		return photo, true
	}
	if f.Photo != nil && f.Photo.ID == id {
		return *f.Photo, true
	}
	return models.Photo{}, false
}

// rowForJobKey resolves the photo a lookup by job key names. The key is a column
// on the row rather than the key of the table, so this reads the same rows the
// id lookup does — and at most one row can carry a key, because it is derived
// from that row's own event and photo ids.
func (f *FakePhotos) rowForJobKey(jobKey string) (models.Photo, bool) {
	for _, photo := range f.Photos {
		if photo.JobKey == jobKey {
			return photo, true
		}
	}
	if f.Photo != nil && f.Photo.JobKey == jobKey {
		return *f.Photo, true
	}
	return models.Photo{}, false
}

func (f *FakePhotos) FindByID(_ context.Context, id uuid.UUID) (*models.Photo, error) {
	f.Finds = append(f.Finds, id)
	if f.FindErr != nil {
		return nil, f.FindErr
	}
	photo, held := f.row(id)
	if !held {
		return nil, interfaces.ErrPhotoNotFound
	}
	return &photo, nil
}

// FindByJobKey answers the same pair FindByID answers, and it has to: the real
// lookup resolves a row or reports interfaces.ErrPhotoNotFound, so (nil, nil) is
// a pair the repository cannot produce. Returning it made a fresh fake panic a
// caller that checked only the error and then read the photo it never got.
//
// Resolved under the key it was handed, as `WHERE job_key = ?` resolves it: the
// key is the only identifier a result and a job share, so a fake that answered
// the row it held whatever it was asked would apply one photo's result to
// another's.
func (f *FakePhotos) FindByJobKey(_ context.Context, jobKey string) (*models.Photo, error) {
	if f.FindErr != nil {
		return nil, f.FindErr
	}
	photo, held := f.rowForJobKey(jobKey)
	if !held {
		return nil, interfaces.ErrPhotoNotFound
	}
	return &photo, nil
}

func (f *FakePhotos) photoID() uuid.UUID {
	if f.Photo == nil {
		return uuid.Nil
	}
	return f.Photo.ID
}

// FindByHashes applies the filter the real query does, over every row the fake
// holds: the event, the hash set, and not failed.
func (f *FakePhotos) FindByHashes(_ context.Context, eventID uuid.UUID, hashes []string) ([]models.Photo, error) {
	// Empty input is answered before the injected error, as the repository
	// answers it before touching the database.
	if len(hashes) == 0 {
		return nil, nil
	}
	if f.HashesErr != nil {
		return nil, f.HashesErr
	}
	rows := make([]models.Photo, 0, len(f.Photos)+1)
	for _, photo := range f.Photos {
		rows = append(rows, photo)
	}
	if _, dup := f.Photos[f.photoID()]; f.Photo != nil && !dup {
		rows = append(rows, *f.Photo)
	}
	var found []models.Photo
	for _, photo := range rows {
		if photo.EventID == eventID && photo.Status != models.PhotoStatusFailed && slices.Contains(hashes, photo.ContentSHA256) {
			found = append(found, photo)
		}
	}
	return found, nil
}

// ListByEvent returns the rows a test configured, without applying the event
// filter or the `mine` join it was handed.
//
// The real query narrows to one event and, when userID is set, to the photos
// that user appears in — a join this fake has no face rows to perform. What it
// records instead is what it was asked: LastListLim/LastListOff and UserFilter,
// so a test can assert the repository was handed the filter the service decided
// on, which is the half of that behaviour a fake without photo_faces can
// honestly check.
//
// "the service decided on" rather than "the client asked for", because those
// stopped being the same thing: an ordinary user is scoped to their own photos
// whether or not they asked, and the client-supplied `mine` can only narrow an
// administrator. A test reading this as a client preference would be testing the
// rule backwards.
func (f *FakePhotos) ListByEvent(_ context.Context, _ uuid.UUID, userID *uuid.UUID, limit, offset int) ([]models.Photo, error) {
	f.LastListLim, f.LastListOff = limit, offset
	f.UserFilter = nil
	if userID != nil {
		filter := *userID
		f.UserFilter = &filter
	}
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	return orEmpty(f.Listed), nil
}

func (f *FakePhotos) ListChangedSince(_ context.Context, _ uuid.UUID, since time.Time, after uuid.UUID, limit int) ([]models.Photo, error) {
	f.ChangedSince, f.ChangedAfter, f.ChangedLimit = since, after, limit
	if f.ChangedErr != nil {
		return nil, f.ChangedErr
	}
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	return orEmpty(f.Changed), nil
}

// transition is the stored write every status move stands for, guarded the way
// the repository's UPDATE is guarded.
//
// The real guard is in the query rather than in a read-then-write —
// `Where("status IN ?", allowedPredecessors(to))`, and ErrIllegalTransition when
// the write matched nothing — so two writers that both read `queued` cannot
// both move the row, and a row in a state the lifecycle is terminal in cannot
// move at all. A double that applied the change regardless would let a test
// assert a move Postgres refuses, which is the one thing a stand-in must not do:
// the guard is the property under test, and a fake without it proves nothing
// about the service being wired to one that has it.
//
// The guard needs a current state to judge, so it applies to the row this fake
// holds — the row a test configured a lifecycle on. A write naming any other id
// is recorded and left alone: the sweeper's tests drive their rows through
// Stale, which is a work queue rather than a row store, and this fake holds no
// current state for those to be judged against.
//
// The status is judged as the test wrote it, with nothing filled in. A Photo
// configured without one is not pending-by-default: no row can hold the empty
// string — the column is `not null default 'pending'` behind a CHECK — so a
// fixture that leaves it unset names a row the database cannot store, and that
// is a bug in the fixture rather than something to paper over here.
//
// The service reads a row back after writing to it, so the change lands on the
// stored photo rather than only being recorded — an assertion would otherwise
// be checking a row that never moved. updated_at moves with every write for the
// same reason the SQL does.
func (f *FakePhotos) transition(id uuid.UUID, to models.PhotoStatus, change func(*models.Photo)) error {
	if f.Photo == nil || f.Photo.ID != id {
		return nil
	}
	if !f.Photo.Status.CanTransitionTo(to) {
		return fmt.Errorf("%w: to %s", interfaces.ErrIllegalTransition, to)
	}
	if change != nil {
		change(f.Photo)
	}
	f.Photo.Status = to
	f.Photo.UpdatedAt = time.Now()
	return nil
}

func (f *FakePhotos) MarkUploaded(_ context.Context, id uuid.UUID) error {
	if f.UploadErr != nil {
		return f.UploadErr
	}
	f.Uploaded = append(f.Uploaded, id)
	return f.transition(id, models.PhotoStatusUploaded, nil)
}

// SetThumbnail is not routed through transition, because the real one is not
// guarded: it is a bare column update with no status clause, so a thumbnail can
// arrive before the object is confirmed or long after the photo completed, and
// neither outcome moves the photo. Giving it a guard here would refuse a write
// the repository performs and would make the two orders something a test could
// not set up.
func (f *FakePhotos) SetThumbnail(_ context.Context, id uuid.UUID, key string) error {
	if f.ThumbnailErr != nil {
		return f.ThumbnailErr
	}
	if f.Thumbnails == nil {
		f.Thumbnails = map[uuid.UUID]string{}
	}
	f.Thumbnails[id] = key
	if f.Photo != nil && f.Photo.ID == id {
		f.Photo.ThumbnailKey = key
		f.Photo.UpdatedAt = time.Now()
	}
	return nil
}

func (f *FakePhotos) MarkQueued(_ context.Context, id uuid.UUID) error {
	if f.MarkErr != nil {
		return f.MarkErr
	}
	f.Queued = append(f.Queued, id)
	return f.transition(id, models.PhotoStatusQueued, func(photo *models.Photo) {
		now := time.Now()
		photo.QueuedAt = &now
		photo.FailureCode = ""
	})
}

func (f *FakePhotos) ListStale(ctx context.Context, statuses []models.PhotoStatus, cutoff time.Time, limit int) ([]models.Photo, error) {
	// Counted before the error is considered, so a sweep that failed still
	// happened: a pass the sweeper was cancelled before is a pass that never
	// ran, whatever it went on to do.
	f.StaleCalls.Add(1)
	f.StaleStatuses = statuses
	f.StaleCutoff = cutoff
	// Recorded so a test can prove the sweeper bounded its own query: this one
	// runs on the process context, which has no deadline of its own.
	_, f.StaleHadDeadline = ctx.Deadline()
	if f.StaleErr != nil {
		return nil, f.StaleErr
	}

	// The real query's four clauses, restated: `status IN ?`, `updated_at < ?`,
	// `ORDER BY updated_at` and LIMIT. A double that recorded them and then
	// returned everything it was configured with would let a test assert a sweep
	// the real one never performs — the limit is the whole reason a backlog is
	// worked down over several passes rather than one, and a row whose status the
	// caller did not ask for is one Postgres would not have returned.
	//
	// The order is not decoration: the limit takes the oldest rows, which is what
	// makes a backlog drain in the order it accumulated rather than leaving one
	// old photo permanently unswept behind a stream of newer ones.
	stale := make([]models.Photo, 0, len(f.Stale))
	for _, photo := range f.Stale {
		if !slices.Contains(statuses, photo.Status) {
			continue
		}
		if !photo.UpdatedAt.Before(cutoff) {
			continue
		}
		stale = append(stale, photo)
	}

	slices.SortStableFunc(stale, func(a, b models.Photo) int {
		return a.UpdatedAt.Compare(b.UpdatedAt)
	})
	if len(stale) > limit {
		stale = stale[:limit]
	}
	return stale, nil
}

func (f *FakePhotos) MarkCompleted(_ context.Context, id uuid.UUID, facesDetected int) error {
	if f.MarkErr != nil {
		return f.MarkErr
	}
	f.Completed = append(f.Completed, id)
	f.FacesDetected = facesDetected
	return f.transition(id, models.PhotoStatusCompleted, func(photo *models.Photo) {
		now := time.Now()
		photo.FacesDetected = facesDetected
		photo.CompletedAt = &now
		photo.FailureCode = ""
	})
}

// MarkFailed consults its own error before it writes anything, like every other
// mutator here and like the guarded UPDATE, which leaves the row untouched when
// it is refused. Applying the change first left a row moved that the real write
// would have left alone.
func (f *FakePhotos) MarkFailed(_ context.Context, id uuid.UUID, code string) error {
	if f.MarkErr != nil {
		return f.MarkErr
	}
	if f.Failed == nil {
		f.Failed = map[uuid.UUID]string{}
	}
	f.Failed[id] = code
	return f.transition(id, models.PhotoStatusFailed, func(photo *models.Photo) {
		now := time.Now()
		// completed_at as well as the code: failure is terminal, and the real
		// write stamps it so an operator can tell when a photo stopped being
		// retried. A fake that left it nil would have a caller reading back a
		// row the repository never produces.
		photo.CompletedAt = &now
		photo.FailureCode = code
	})
}

// FailPending mirrors the guarded UPDATE, `WHERE id = ? AND status = 'pending'`:
// a row that is missing or not pending, in the table or held singly, is left
// alone and reported as not claimed.
func (f *FakePhotos) FailPending(ctx context.Context, id uuid.UUID, code string) (bool, error) {
	if f.MarkErr != nil {
		return false, f.MarkErr
	}
	if photo, held := f.row(id); !held || photo.Status != models.PhotoStatusPending {
		return false, nil
	}
	return true, f.MarkFailed(ctx, id, code)
}

// update writes a change to the row id names, wherever the fake holds it.
func (f *FakePhotos) update(id uuid.UUID, change func(*models.Photo)) {
	if photo, held := f.Photos[id]; held {
		change(&photo)
		f.Photos[id] = photo
		return
	}
	if f.Photo != nil && f.Photo.ID == id {
		change(f.Photo)
	}
}

// TouchPending records the touch and moves updated_at on a held pending row, as
// `UPDATE … WHERE id = ? AND status = 'pending'` does, reporting whether it did.
func (f *FakePhotos) TouchPending(_ context.Context, id uuid.UUID) (bool, error) {
	if f.BeforeTouch != nil {
		f.BeforeTouch()
	}
	if f.MarkErr != nil {
		return false, f.MarkErr
	}
	f.Touched = append(f.Touched, id)
	touched := false
	f.update(id, func(photo *models.Photo) {
		if photo.Status == models.PhotoStatusPending {
			photo.UpdatedAt = time.Now()
			touched = true
		}
	})
	return touched, nil
}

// FailStalePending mirrors `WHERE id = ? AND status = 'pending' AND updated_at <
// cutoff` against the held row, not the Stale snapshot, so a touch after the
// listing makes the claim lose.
func (f *FakePhotos) FailStalePending(_ context.Context, id uuid.UUID, cutoff time.Time, code string) (bool, error) {
	if f.MarkErr != nil {
		return false, f.MarkErr
	}
	if err := f.StaleClaimErr[id]; err != nil {
		return false, err
	}
	photo, held := f.row(id)
	if !held || photo.Status != models.PhotoStatusPending || !photo.UpdatedAt.Before(cutoff) {
		return false, nil
	}
	if f.Failed == nil {
		f.Failed = map[uuid.UUID]string{}
	}
	f.Failed[id] = code
	f.update(id, func(photo *models.Photo) {
		now := time.Now()
		photo.Status = models.PhotoStatusFailed
		photo.FailureCode = code
		photo.CompletedAt = &now
		photo.UpdatedAt = now
	})
	if f.AfterStaleClaim != nil {
		f.AfterStaleClaim()
	}
	return true, nil
}

type FakeBlobs struct {
	StatSize  int64
	StatErr   error
	Prefix    []byte
	PrefixErr error
	DeleteErr error
	// DeleteErrOnKey fails the delete of chosen keys, so a test can fail one object
	// in a sweep without failing the rest.
	DeleteErrOnKey map[string]error
	// OnDelete runs as a single object's delete starts.
	OnDelete   func()
	PresignErr error

	StatCalls       int
	StatHadDeadline bool
	// statSizeOnCall overrides the size a chosen lookup reports, so a test can
	// have a valid original and an oversized thumbnail beside it.
	StatSizeOnCall func(call int) (int64, bool)
	// statErrOnCall fails a chosen lookup by its 1-based number, so a test can
	// have the original resolve and the thumbnail beside it not exist.
	StatErrOnCall func(call int, key string) error
	// PrefixOnCall overrides what a chosen read reports, keyed by the 1-based
	// call number and the object key. ReadPrefix returns one value for every
	// key, which cannot express the case this exists for: an original that is
	// an image with something else sitting at the thumbnail key beside it.
	PrefixOnCall func(call int, key string) ([]byte, bool)
	PrefixCalls  int

	// Hash is what SHA256 reports for every object. HashCalls counts the reads
	// so a test can prove the whole-object download was never paid for.
	Hash            string
	HashErr         error
	HashCalls       int
	HashHadDeadline bool
	// HashTimeLeft is how long the last SHA256 call had before its deadline.
	HashTimeLeft time.Duration

	PresignedSizes []int64
	// PresignedChecksums is the checksum of every upload signed, in signing order,
	// with "" for an upload that carries none.
	PresignedChecksums []string
	// SignedBuckets is the bucket of every URL signed, uploads and downloads alike.
	SignedBuckets []string
	Deleted       []string
	DeletedFrom   map[string][]string
	// DeleteManyCalls counts the batches, so a test can tell one from several.
	DeleteManyCalls int
}

func (f *FakeBlobs) PresignUpload(_ context.Context, bucket, objectKey string, contentLength int64, checksumSHA256 string) (*interfaces.PresignedUpload, error) {
	if f.PresignErr != nil {
		return nil, f.PresignErr
	}
	f.SignedBuckets = append(f.SignedBuckets, bucket)
	f.PresignedSizes = append(f.PresignedSizes, contentLength)
	f.PresignedChecksums = append(f.PresignedChecksums, checksumSHA256)
	return &interfaces.PresignedUpload{
		URL:     "https://storage.test/upload/" + objectKey,
		Method:  http.MethodPut,
		Headers: map[string]string{"Content-Length": fmt.Sprint(contentLength)},
	}, nil
}

func (f *FakeBlobs) DeleteMany(_ context.Context, bucket string, objectKeys []string) error {
	f.DeleteManyCalls++
	f.Deleted = append(f.Deleted, objectKeys...)
	if f.DeletedFrom == nil {
		f.DeletedFrom = map[string][]string{}
	}
	f.DeletedFrom[bucket] = append(f.DeletedFrom[bucket], objectKeys...)
	return f.DeleteErr
}

func (f *FakeBlobs) PresignDownload(_ context.Context, bucket, objectKey string, _ time.Duration) (string, error) {
	// It honours presignErr like PresignUpload does. A double that can only
	// succeed cannot stand in for code whose whole job is to handle a failure.
	if f.PresignErr != nil {
		return "", f.PresignErr
	}
	f.SignedBuckets = append(f.SignedBuckets, bucket)
	return "https://storage.test/download/" + objectKey, nil
}

func (f *FakeBlobs) Stat(ctx context.Context, _, key string) (int64, error) {
	// Recorded so a test can prove the caller bounded the call. The reconciler
	// runs on the process context, which has no deadline of its own, so without
	// an explicit bound one stall would end the sweeper for the process's life.
	_, f.StatHadDeadline = ctx.Deadline()
	f.StatCalls++
	if f.StatSizeOnCall != nil {
		if size, ok := f.StatSizeOnCall(f.StatCalls); ok {
			return size, nil
		}
	}
	if f.StatErrOnCall != nil {
		if err := f.StatErrOnCall(f.StatCalls, key); err != nil {
			return 0, err
		}
	}
	return f.StatSize, f.StatErr
}

func (f *FakeBlobs) ReadPrefix(_ context.Context, _, key string, _ int) ([]byte, error) {
	f.PrefixCalls++
	if f.PrefixOnCall != nil {
		if prefix, ok := f.PrefixOnCall(f.PrefixCalls, key); ok {
			return prefix, nil
		}
	}
	return f.Prefix, f.PrefixErr
}

func (f *FakeBlobs) SHA256(ctx context.Context, _, _ string) (string, error) {
	deadline, hasDeadline := ctx.Deadline()
	f.HashHadDeadline = hasDeadline
	f.HashTimeLeft = time.Until(deadline)
	f.HashCalls++
	return f.Hash, f.HashErr
}

func (f *FakeBlobs) Delete(ctx context.Context, bucket, objectKey string) error {
	if f.OnDelete != nil {
		f.OnDelete()
	}
	// A real delete on a done context fails before it reaches storage.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.DeleteErrOnKey[objectKey]; err != nil {
		return err
	}
	f.Deleted = append(f.Deleted, objectKey)
	if f.DeletedFrom == nil {
		f.DeletedFrom = map[string][]string{}
	}
	f.DeletedFrom[bucket] = append(f.DeletedFrom[bucket], objectKey)
	return f.DeleteErr
}

// PhotoBucket is the bucket the fakes store photos against, and it differs from
// the configured one on purpose — see FakeEvents.ListObjectKeys.
const PhotoBucket = "photo-bucket"

// EventsSettings is the configuration under test: small, explicit limits so a
// boundary case can be written without arithmetic.
func EventsSettings() service.ServiceSettings {
	return service.ServiceSettings{
		Bucket:         "test-bucket",
		MaxUploadBytes: 1 << 20,
		UploadURLTTL:   15 * time.Minute,
		MaxBatchSize:   3,
	}
}
