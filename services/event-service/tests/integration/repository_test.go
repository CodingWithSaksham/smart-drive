package integration_test

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/repository"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The repositories are the layer the service tests cannot reach: they drive
// fakes, so every query here — the transition guard, the counting subquery, the
// join behind "my photos", the keyset cursor — was executed by nothing at all
// before this file. Two of the bugs review found on this branch lived in exactly
// that gap.
//
// They skip without DATABASE_URL, which the compose test profile sets.

// fixture is one event of its own, removed with everything it owns.
type fixture struct {
	db     *gorm.DB
	events *repository.EventRepository
	photos *repository.PhotoRepository
	faces  *repository.PhotoFaceRepository
	event  models.Event
	owner  uuid.UUID
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	db := testDB(t)
	owner := uuid.New()
	event := models.Event{
		ID:      uuid.New(),
		OwnerID: owner,
		Name:    "repo-test-" + uuid.New().String(),
	}
	if err := db.Create(&event).Error; err != nil {
		t.Fatalf("create the event: %v", err)
	}
	t.Cleanup(func() {
		// The cascade takes the photos, their faces and their ledger rows.
		if err := db.Exec("DELETE FROM events WHERE id = ?", event.ID).Error; err != nil {
			t.Errorf("clean up event %s: %v", event.ID, err)
		}
	})

	return &fixture{
		db:     db,
		events: repository.NewEventRepository(db),
		photos: repository.NewPhotoRepository(db),
		faces:  repository.NewPhotoFaceRepository(db),
		event:  event,
		owner:  owner,
	}
}

// photo inserts n photos in one batch, the way an upload batch is created.
func (f *fixture) photo(t *testing.T, status models.PhotoStatus, n int) []models.Photo {
	t.Helper()

	photos := make([]models.Photo, 0, n)
	for range n {
		id := uuid.New()
		photos = append(photos, models.Photo{
			ID:        id,
			EventID:   f.event.ID,
			Bucket:    "photo-bucket",
			ObjectKey: "events/" + f.event.ID.String() + "/" + id.String() + ".jpg",
			Status:    status,
		})
	}
	if err := f.photos.CreateBatch(context.Background(), photos); err != nil {
		t.Fatalf("create %d photos: %v", n, err)
	}
	return photos
}

// matches reads a photo's stored faces, best first.
//
// It queries the table rather than going through the repository, because that is
// where the rows live and nothing in the production API lists them: the service
// returns a photo, and which users are in it is read through the listing's join.
func (f *fixture) matches(t *testing.T, photoID uuid.UUID) []models.PhotoFace {
	t.Helper()

	var faces []models.PhotoFace
	if err := f.db.Where("photo_id = ?", photoID).Order("distance").Find(&faces).Error; err != nil {
		t.Fatalf("read the matches for %s: %v", photoID, err)
	}
	return faces
}

// ---- EventRepository ----

func TestEventRepositoryRoundTrip(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	found, err := f.events.FindByID(ctx, f.event.ID, nil)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if found.Name != f.event.Name || found.OwnerID != f.owner {
		t.Errorf("read back %+v, want the row that was written", found)
	}

	t.Run("a missing event is not found", func(t *testing.T) {
		if _, err := f.events.FindByID(ctx, uuid.New(), nil); !errors.Is(err, interfaces.ErrEventNotFound) {
			t.Errorf("err = %v, want ErrEventNotFound", err)
		}
	})
}

// TestEventRepositoryCountsPhotos is the test the computed column never had.
//
// `photo_count` is not stored; the query computes it. Read with the field tagged
// `gorm:"-"` it came back as zero for every event — a wrong answer nothing
// errored on — and only a real database can tell the two apart.
func TestEventRepositoryCountsPhotos(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	t.Run("no photos is zero", func(t *testing.T) {
		found, err := f.events.FindByID(ctx, f.event.ID, nil)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		if found.PhotoCount != 0 {
			t.Errorf("photo_count = %d, want 0", found.PhotoCount)
		}
	})

	f.photo(t, models.PhotoStatusUploaded, 3)

	t.Run("the count is the photos that exist", func(t *testing.T) {
		found, err := f.events.FindByID(ctx, f.event.ID, nil)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		if found.PhotoCount != 3 {
			t.Errorf("photo_count = %d, want 3", found.PhotoCount)
		}
	})

	t.Run("the listing carries it too", func(t *testing.T) {
		events, err := f.events.List(ctx, "", 100, 0, nil)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		for _, event := range events {
			if event.ID == f.event.ID && event.PhotoCount != 3 {
				t.Errorf("listed photo_count = %d, want 3", event.PhotoCount)
			}
		}
	})
}

// A pending photo may never arrive and a failed one never will, so neither is a
// photo the event holds.
func TestPhotoCountExcludesPendingAndFailed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	for _, status := range models.AllStatuses() {
		f.photo(t, status, 1)
	}

	found, err := f.events.FindByID(ctx, f.event.ID, nil)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if found.PhotoCount != 3 {
		t.Errorf("photo_count = %d, want 3", found.PhotoCount)
	}

	events, err := f.events.List(ctx, f.event.Name, 100, 0, nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	listed := false
	for _, event := range events {
		if event.ID == f.event.ID {
			listed = true
			if event.PhotoCount != 3 {
				t.Errorf("listed photo_count = %d, want 3", event.PhotoCount)
			}
		}
	}
	if !listed {
		t.Error("the event is missing from the listing")
	}
}

func TestEventRepositoryListPages(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Another event of this test's own, so there is a second page to fetch.
	another := &models.Event{ID: uuid.New(), OwnerID: uuid.New(), Name: "repo-test-" + uuid.New().String()}
	if err := f.events.Create(ctx, another); err != nil {
		t.Fatalf("create the second event: %v", err)
	}
	t.Cleanup(func() {
		if err := f.db.Exec("DELETE FROM events WHERE id = ?", another.ID).Error; err != nil {
			t.Errorf("clean up the second event: %v", err)
		}
	})

	first, err := f.events.List(ctx, "", 1, 0, nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("a limit of one returned %d rows", len(first))
	}

	second, err := f.events.List(ctx, "", 1, 1, nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(second) == 1 && second[0].ID == first[0].ID {
		t.Error("the second page repeated the first page's row")
	}

	total, err := f.events.Count(ctx, "", nil)
	if err != nil {
		t.Fatalf("Count: %v", err)
	}
	if total < 2 {
		t.Errorf("Count = %d, want at least the two rows this test inserted", total)
	}
}

// TestEventRepositoryVisibility is the query the two roles turn on: an ordinary
// user is shown the events they appear in, and an administrator — who passes no
// filter at all — sees the catalogue.
//
// It belongs here rather than above a fake, because the filter is an EXISTS over
// photo_faces folded into a paging query and an EXISTS is exactly what a fake
// cannot check: a fake can report the argument it was handed, and nothing more,
// so a clause that named the wrong column would satisfy every test above this
// tier while filtering nothing.
func TestEventRepositoryVisibility(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// A second event, so "filtered out" has something to leave out that is not
	// merely a row nobody created.
	other := &models.Event{ID: uuid.New(), OwnerID: uuid.New(), Name: "repo-test-" + uuid.New().String()}
	if err := f.events.Create(ctx, other); err != nil {
		t.Fatalf("create the second event: %v", err)
	}
	t.Cleanup(func() {
		if err := f.db.Exec("DELETE FROM events WHERE id = ?", other.ID).Error; err != nil {
			t.Errorf("clean up the second event: %v", err)
		}
	})

	appears := uuid.New()
	absent := uuid.New()

	photos := f.photo(t, models.PhotoStatusCompleted, 1)
	if err := f.faces.ReplaceMatches(ctx, photos[0].ID, f.event.ID, []models.Match{
		{UserID: appears, Distance: 0.1},
	}); err != nil {
		t.Fatalf("record a match: %v", err)
	}

	t.Run("no filter reads an event the reader is not in", func(t *testing.T) {
		found, err := f.events.FindByID(ctx, f.event.ID, nil)
		if err != nil {
			t.Fatalf("FindByID with no filter: %v", err)
		}
		if found.ID != f.event.ID {
			t.Errorf("read event %s, want %s", found.ID, f.event.ID)
		}
	})

	t.Run("a user the event holds a match for reads it", func(t *testing.T) {
		if _, err := f.events.FindByID(ctx, f.event.ID, &appears); err != nil {
			t.Errorf("FindByID for a user matched in the event: %v", err)
		}
	})

	t.Run("a user it does not match gets the same answer as a missing event", func(t *testing.T) {
		_, err := f.events.FindByID(ctx, f.event.ID, &absent)
		// The identity matters as much as the refusal: a distinct sentinel here
		// would be a second answer a client could tell from "no such event", and
		// the two must be indistinguishable.
		if !errors.Is(err, interfaces.ErrEventNotFound) {
			t.Errorf("err = %v, want ErrEventNotFound", err)
		}
	})

	t.Run("the listing is narrowed and the total with it", func(t *testing.T) {
		visible, err := f.events.List(ctx, "", 100, 0, &appears)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(visible) != 1 || visible[0].ID != f.event.ID {
			t.Fatalf("a user matched in one event was listed %d events, want just that one", len(visible))
		}

		total, err := f.events.Count(ctx, "", &appears)
		if err != nil {
			t.Fatalf("Count: %v", err)
		}
		// Count is handed the same filter as List, and this is what says so: a
		// total over the whole catalogue next to a page of one leaves a client
		// paging for rows the query will never return.
		if total != 1 {
			t.Errorf("Count = %d beside a page of %d, want 1", total, len(visible))
		}
	})

	t.Run("a user in nothing is listed nothing", func(t *testing.T) {
		visible, err := f.events.List(ctx, "", 100, 0, &absent)
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if len(visible) != 0 {
			t.Errorf("a user matched in no event was listed %d", len(visible))
		}
	})
}

// TestEventRepositorySearch covers the name filter: a case-insensitive substring
// match whose user-supplied wildcards are literal, counted with the same filter,
// and applied together with visibility rather than instead of it.
func TestEventRepositorySearch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// A token no other row in a shared database carries, so each search below is
	// narrowed to this test's rows.
	token := uuid.New().String()
	appears := uuid.New()

	names := []string{
		token + " Convocation 100% Day",
		token + " Convocation 1000 Day",
		token + " Farewell_Party",
		token + " FarewellXParty",
		token + ` back\slash`,
	}
	// The fixture's own event is the first, and the only one `appears` is in.
	if err := f.db.Model(&f.event).Update("name", names[0]).Error; err != nil {
		t.Fatalf("rename the fixture event: %v", err)
	}
	for _, name := range names[1:] {
		event := models.Event{ID: uuid.New(), OwnerID: uuid.New(), Name: name}
		if err := f.events.Create(ctx, &event); err != nil {
			t.Fatalf("create %q: %v", name, err)
		}
		t.Cleanup(func() { f.db.Exec("DELETE FROM events WHERE id = ?", event.ID) })
	}
	photo := f.photo(t, models.PhotoStatusCompleted, 1)[0]
	if err := f.faces.ReplaceMatches(ctx, photo.ID, f.event.ID, []models.Match{{UserID: appears, Distance: 0.1}}); err != nil {
		t.Fatalf("record a match: %v", err)
	}

	tests := []struct {
		name      string
		query     string
		visibleTo *uuid.UUID
		want      []string
	}{
		{"case-insensitive substring", token + " convocation", nil, names[:2]},
		{"percent is literal", "100% day", nil, names[:1]},
		{"underscore is literal", token + " farewell_party", nil, names[2:3]},
		{"backslash is literal", `back\slash`, nil, names[4:]},
		{"no match", token + " nothing", nil, nil},
		{"the filter and visibility apply together", token + " convocation", &appears, names[:1]},
		{"visibility still hides a match", token + " farewell", &appears, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := f.events.List(ctx, test.query, 100, 0, test.visibleTo)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			gotNames := []string{}
			for _, event := range got {
				gotNames = append(gotNames, event.Name)
			}
			want := append([]string{}, test.want...)
			sort.Strings(gotNames)
			sort.Strings(want)
			if !reflect.DeepEqual(gotNames, want) {
				t.Errorf("List(%q) = %q, want %q", test.query, gotNames, want)
			}

			total, err := f.events.Count(ctx, test.query, test.visibleTo)
			if err != nil {
				t.Fatalf("Count: %v", err)
			}
			if int(total) != len(want) {
				t.Errorf("Count(%q) = %d, want %d", test.query, total, len(want))
			}
		})
	}
}

// TestEventRepositoryListsBothObjectsOfAPhoto covers the key a delete has to
// find and cannot derive: once the rows are gone, thumbnail_key is the only
// thing that named the thumbnail.
func TestEventRepositoryListsBothObjectsOfAPhoto(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusUploaded, 1)
	thumbnailKey := "events/" + f.event.ID.String() + "/thumbnails/" + photos[0].ID.String() + ".jpg"
	if err := f.photos.SetThumbnail(ctx, photos[0].ID, thumbnailKey); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}

	refs, err := f.events.ListObjectKeys(ctx, f.event.ID)
	if err != nil {
		t.Fatalf("ListObjectKeys: %v", err)
	}
	if len(refs) != 2 {
		t.Fatalf("listed %d objects, want the original and its thumbnail: %+v", len(refs), refs)
	}

	found := map[string]bool{}
	for _, ref := range refs {
		found[ref.Key] = true
		// The bucket each object was stored against, not the configured one.
		if ref.Bucket != "photo-bucket" {
			t.Errorf("object %q came back in bucket %q, want the photo's own", ref.Key, ref.Bucket)
		}
	}
	if !found[photos[0].ObjectKey] || !found[thumbnailKey] {
		t.Errorf("listed %v, want both %q and %q", found, photos[0].ObjectKey, thumbnailKey)
	}
}

// TestEventRepositoryListsAThumbnailNoRowRecords covers the object the delete
// would otherwise leave behind.
//
// A client that uploads a thumbnail and abandons the batch leaves bytes in the
// bucket with thumbnail_key still empty, and the key is derived rather than
// stored — so the row names nothing, the listing is the last chance to find it,
// and after the cascade there is no second one.
func TestEventRepositoryListsAThumbnailNoRowRecords(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusPending, 1)
	derived := "events/" + f.event.ID.String() + "/thumbnails/" + photos[0].ID.String() + ".jpg"

	if got := photos[0].ThumbnailKey; got != "" {
		t.Fatalf("the fixture recorded %q, so this test is not covering an unrecorded thumbnail", got)
	}

	refs, err := f.events.ListObjectKeys(ctx, f.event.ID)
	if err != nil {
		t.Fatalf("ListObjectKeys: %v", err)
	}

	found := map[string]bool{}
	for _, ref := range refs {
		found[ref.Key] = true
	}
	if !found[photos[0].ObjectKey] {
		t.Errorf("listed %v, want the original %q", found, photos[0].ObjectKey)
	}
	if !found[derived] {
		t.Errorf("listed %v, want the derived thumbnail %q: nothing else can name it once the rows are gone", found, derived)
	}
	if len(refs) != 2 {
		t.Errorf("listed %d objects, want the original and its derived thumbnail: %+v", len(refs), refs)
	}
}

// TestEventRepositoryListsARecordedThumbnailUnderAnotherKey covers the arm that
// TestEventRepositoryListsBothObjectsOfAPhoto cannot reach.
//
// That one records the key objectkey.Thumbnail derives, which is what this
// revision writes, so the two always agree and the branch that returns the
// recorded key is never taken. A key from an older revision, or from a client
// following a convention of its own, is the case the branch exists for: there
// the derived key names an object that was never written, and the recorded one
// is the only name the bytes that did land have.
func TestEventRepositoryListsARecordedThumbnailUnderAnotherKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusUploaded, 1)
	derived := "events/" + f.event.ID.String() + "/thumbnails/" + photos[0].ID.String() + ".jpg"
	recorded := "events/" + f.event.ID.String() + "/thumbs/" + photos[0].ID.String() + ".jpeg"

	// The two have to differ, or this test is the one above with a longer name.
	if recorded == derived {
		t.Fatalf("the recorded key is the derived one, so the branch under test is not reached")
	}
	if err := f.photos.SetThumbnail(ctx, photos[0].ID, recorded); err != nil {
		t.Fatalf("SetThumbnail: %v", err)
	}

	refs, err := f.events.ListObjectKeys(ctx, f.event.ID)
	if err != nil {
		t.Fatalf("ListObjectKeys: %v", err)
	}

	found := map[string]bool{}
	for _, ref := range refs {
		found[ref.Key] = true
		if ref.Bucket != "photo-bucket" {
			t.Errorf("object %q came back in bucket %q, want the photo's own", ref.Key, ref.Bucket)
		}
	}
	if !found[photos[0].ObjectKey] {
		t.Errorf("listed %v, want the original %q", found, photos[0].ObjectKey)
	}
	if !found[recorded] {
		t.Errorf("listed %v, want the recorded thumbnail %q: that is the object that exists, and the cleanup would leave it in the bucket for ever", found, recorded)
	}
	// The derived key is returned whether or not it was recorded — deleting a key
	// nobody wrote is a no-op, and the alternative is guessing which of the two
	// the row meant.
	if !found[derived] {
		t.Errorf("listed %v, want the derived key %q as well", found, derived)
	}
	if len(refs) != 3 {
		t.Errorf("listed %d objects for one photo, want the original, the recorded thumbnail and the derived key: %+v", len(refs), refs)
	}
}

func TestEventRepositoryDeleteCascades(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusQueued, 2)
	if err := f.faces.ReplaceMatches(ctx, photos[0].ID, f.event.ID, []models.Match{{UserID: uuid.New(), Distance: 0.2}}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}

	if _, err := f.events.Delete(ctx, f.event.ID, time.Hour); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if _, err := f.events.FindByID(ctx, f.event.ID, nil); !errors.Is(err, interfaces.ErrEventNotFound) {
		t.Errorf("the event survives its own delete: %v", err)
	}
	if _, err := f.photos.FindByID(ctx, photos[0].ID); !errors.Is(err, interfaces.ErrPhotoNotFound) {
		t.Errorf("a photo survives the event delete: %v", err)
	}

	// The face rows go with it — a foreign key GORM would not have created from
	// the column alone, and whose absence left orphans no API could reach.
	var faces int64
	if err := f.db.Model(&models.PhotoFace{}).Where("photo_id = ?", photos[0].ID).Count(&faces).Error; err != nil {
		t.Fatalf("count the face rows: %v", err)
	}
	if faces != 0 {
		t.Errorf("%d face rows survived the event delete", faces)
	}

	t.Run("deleting it twice is a not-found", func(t *testing.T) {
		if _, err := f.events.Delete(ctx, f.event.ID, time.Hour); !errors.Is(err, interfaces.ErrEventNotFound) {
			t.Errorf("err = %v, want ErrEventNotFound", err)
		}
	})
}

// ---- PhotoRepository ----

func TestPhotoRepositoryFinds(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusUploaded, 1)
	jobKey := "evt:" + f.event.ID.String() + "/photo:" + photos[0].ID.String()
	if err := f.photos.MarkQueued(ctx, photos[0].ID); err != nil {
		t.Fatalf("MarkQueued: %v", err)
	}
	if err := f.db.Model(&models.Photo{}).Where("id = ?", photos[0].ID).Update("job_key", jobKey).Error; err != nil {
		t.Fatalf("stamp the job key: %v", err)
	}

	t.Run("by id", func(t *testing.T) {
		found, err := f.photos.FindByID(ctx, photos[0].ID)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		if found.EventID != f.event.ID {
			t.Errorf("event = %s, want %s", found.EventID, f.event.ID)
		}
	})

	t.Run("by job key", func(t *testing.T) {
		found, err := f.photos.FindByJobKey(ctx, jobKey)
		if err != nil {
			t.Fatalf("FindByJobKey: %v", err)
		}
		if found.ID != photos[0].ID {
			t.Errorf("photo = %s, want %s", found.ID, photos[0].ID)
		}
	})

	t.Run("a missing photo is not found", func(t *testing.T) {
		if _, err := f.photos.FindByID(ctx, uuid.New()); !errors.Is(err, interfaces.ErrPhotoNotFound) {
			t.Errorf("err = %v, want ErrPhotoNotFound", err)
		}
		if _, err := f.photos.FindByJobKey(ctx, "evt:nobody/photo:nobody"); !errors.Is(err, interfaces.ErrPhotoNotFound) {
			t.Errorf("err = %v, want ErrPhotoNotFound", err)
		}
	})
}

// TestPhotoRepositoryScopesToAUser is the join behind "my photos", and the
// privacy rule that rests on it: a viewer sees the photos they are in and
// nothing else.
func TestPhotoRepositoryScopesToAUser(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusCompleted, 3)
	me := uuid.New()
	someoneElse := uuid.New()

	// I am in the first two; someone else is in the last.
	if err := f.faces.ReplaceMatches(ctx, photos[0].ID, f.event.ID, []models.Match{{UserID: me, Distance: 0.1}}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}
	if err := f.faces.ReplaceMatches(ctx, photos[1].ID, f.event.ID, []models.Match{{UserID: me, Distance: 0.2}}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}
	if err := f.faces.ReplaceMatches(ctx, photos[2].ID, f.event.ID, []models.Match{{UserID: someoneElse, Distance: 0.3}}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}

	t.Run("no filter lists the event", func(t *testing.T) {
		listed, err := f.photos.ListByEvent(ctx, f.event.ID, nil, 100, 0)
		if err != nil {
			t.Fatalf("ListByEvent: %v", err)
		}
		if len(listed) != 3 {
			t.Errorf("listed %d photos, want 3", len(listed))
		}
	})

	t.Run("a filter lists only that user's photos", func(t *testing.T) {
		listed, err := f.photos.ListByEvent(ctx, f.event.ID, &me, 100, 0)
		if err != nil {
			t.Fatalf("ListByEvent: %v", err)
		}
		if len(listed) != 2 {
			t.Fatalf("listed %d photos, want the 2 this user is in", len(listed))
		}
		for _, photo := range listed {
			if photo.ID == photos[2].ID {
				t.Error("the listing returned a photo this user is not in")
			}
		}
	})

	t.Run("the count matches the filter it was given", func(t *testing.T) {
		all, err := f.photos.CountByEvent(ctx, f.event.ID, nil)
		if err != nil {
			t.Fatalf("CountByEvent: %v", err)
		}
		if all != 3 {
			t.Errorf("unfiltered count = %d, want 3", all)
		}

		mine, err := f.photos.CountByEvent(ctx, f.event.ID, &me)
		if err != nil {
			t.Fatalf("CountByEvent: %v", err)
		}
		if mine != 2 {
			t.Errorf("filtered count = %d, want 2 — a total for the whole event would leave a client paging forever", mine)
		}
	})
}

// TestPhotoRepositoryCursorPagesABatch is the bug the cursor exists for.
//
// A batch is one statement and GORM stamps every row of it with a single
// timestamp, so a cursor made of the time alone cannot say where one page ended:
// the client advances to the batch's timestamp and the rows past the first page
// never satisfy "greater than" it again.
func TestPhotoRepositoryCursorPagesABatch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusPending, 5)

	// Every row of the batch shares a timestamp — which is the whole problem.
	var distinct int64
	if err := f.db.Model(&models.Photo{}).
		Where("event_id = ?", f.event.ID).
		Distinct("updated_at").Count(&distinct).Error; err != nil {
		t.Fatalf("count distinct timestamps: %v", err)
	}
	if distinct != 1 {
		t.Fatalf("the batch has %d distinct timestamps, so this test is not exercising the case it was written for", distinct)
	}

	since := time.Now().Add(-time.Hour)
	after := uuid.Nil
	seen := map[uuid.UUID]bool{}

	for page := 0; page < len(photos)+1; page++ {
		rows, err := f.photos.ListChangedSince(ctx, f.event.ID, since, after, 1)
		if err != nil {
			t.Fatalf("ListChangedSince: %v", err)
		}
		if len(rows) == 0 {
			break
		}

		seen[rows[0].ID] = true
		// The cursor the handler hands back: both halves of the last row.
		since, after = rows[0].UpdatedAt, rows[0].ID
	}

	if len(seen) != len(photos) {
		t.Errorf("paging the batch reached %d of %d photos — a cursor that cannot tell rows apart hides the rest", len(seen), len(photos))
	}
	for _, photo := range photos {
		if !seen[photo.ID] {
			t.Errorf("photo %s was never returned by the cursor", photo.ID)
		}
	}
}

func TestPhotoRepositoryListStale(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	f.photo(t, models.PhotoStatusUploaded, 2)
	f.photo(t, models.PhotoStatusQueued, 1)

	t.Run("only the statuses asked for", func(t *testing.T) {
		stale, err := f.photos.ListStale(ctx, []models.PhotoStatus{models.PhotoStatusUploaded}, time.Now().Add(time.Minute), 100)
		if err != nil {
			t.Fatalf("ListStale: %v", err)
		}
		for _, photo := range stale {
			if photo.EventID != f.event.ID {
				continue
			}
			if photo.Status != models.PhotoStatusUploaded {
				t.Errorf("swept a %s photo, want only uploaded", photo.Status)
			}
		}
	})

	t.Run("nothing is stale before the cut-off", func(t *testing.T) {
		// The cut-off is what stops the sweeper racing the request that is about
		// to publish the job itself.
		stale, err := f.photos.ListStale(ctx, []models.PhotoStatus{models.PhotoStatusUploaded}, time.Now().Add(-time.Hour), 100)
		if err != nil {
			t.Fatalf("ListStale: %v", err)
		}
		for _, photo := range stale {
			if photo.EventID == f.event.ID {
				t.Errorf("photo %s is inside the cut-off but was swept", photo.ID)
			}
		}
	})
}

// TestPhotoRepositoryListStaleTakesAStatusSetAndALimit covers the two arguments
// the test above never varies.
//
// ListStale takes a set of statuses, and what is pinned here is the contract for
// one: a row matches when its status is any of those given. The sweeper that
// calls it today names a single status — it deliberately does not sweep
// `queued`, because a queued photo whose result was lost cannot be recovered by
// republishing — so the set is a property of this query rather than of that
// caller, and a second caller naming two statuses gets a query that already
// means the right thing.
//
// The limit is what bounds a pass on a deployment with more stale rows than one
// process should load at a time.
func TestPhotoRepositoryListStaleTakesAStatusSetAndALimit(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	uploaded := f.photo(t, models.PhotoStatusUploaded, 2)
	queued := f.photo(t, models.PhotoStatusQueued, 2)
	unconfirmed := f.photo(t, models.PhotoStatusPending, 1)

	wanted := []models.PhotoStatus{models.PhotoStatusUploaded, models.PhotoStatusQueued}
	cutoff := time.Now().Add(time.Minute)

	// The sweep is not scoped to an event, so every assertion below counts only
	// the rows this fixture created rather than trusting the whole result.
	isMine := map[uuid.UUID]bool{}
	inserted := map[models.PhotoStatus]int{}
	for _, photo := range uploaded {
		isMine[photo.ID] = true
		inserted[photo.Status]++
	}
	for _, photo := range queued {
		isMine[photo.ID] = true
		inserted[photo.Status]++
	}
	// The pending photo is in the id set so the control can recognise it, and out
	// of `inserted` so a sweep that returned one is still a failure.
	for _, photo := range unconfirmed {
		isMine[photo.ID] = true
	}
	mineByStatus := func(photos []models.Photo) map[models.PhotoStatus]int {
		byStatus := map[models.PhotoStatus]int{}
		for _, photo := range photos {
			if isMine[photo.ID] {
				byStatus[photo.Status]++
			}
		}
		return byStatus
	}

	t.Run("every status in the slice is swept, and nothing else", func(t *testing.T) {
		// The pending photo is the control: it is exactly as old as the others, so
		// a sweep that filtered on the cut-off and not on the statuses would return
		// it — which is what makes its absence below an assertion rather than an
		// accident of the fixture.
		control, err := f.photos.ListStale(ctx, []models.PhotoStatus{models.PhotoStatusPending}, cutoff, 1000)
		if err != nil {
			t.Fatalf("ListStale: %v", err)
		}
		if got := mineByStatus(control)[models.PhotoStatusPending]; got != len(unconfirmed) {
			t.Fatalf("the control swept %d of this event's %d pending photos: with those rows unreachable, their absence from the sweep below would prove nothing", got, len(unconfirmed))
		}

		stale, err := f.photos.ListStale(ctx, wanted, cutoff, 1000)
		if err != nil {
			t.Fatalf("ListStale: %v", err)
		}

		swept := mineByStatus(stale)
		for status, want := range inserted {
			if swept[status] != want {
				t.Errorf("swept %d %s photos, want the %d this event has: a status the slice names is being ignored", swept[status], status, want)
			}
		}
		for status, count := range swept {
			if _, asked := inserted[status]; !asked {
				t.Errorf("swept %d %s photos, which were not asked for", count, status)
			}
		}
	})

	t.Run("a limit smaller than the matching set truncates", func(t *testing.T) {
		stale, err := f.photos.ListStale(ctx, wanted, cutoff, 2)
		if err != nil {
			t.Fatalf("ListStale: %v", err)
		}
		if len(stale) != 2 {
			t.Errorf("a limit of 2 returned %d rows, want 2", len(stale))
		}

		// And the set it was told to cut is larger than that. Counted over this
		// event's rows, because the sweep is table-wide: without it, a sweep whose
		// matching set really was two rows would pass the check above.
		all, err := f.photos.ListStale(ctx, wanted, cutoff, 1000)
		if err != nil {
			t.Fatalf("ListStale: %v", err)
		}
		ours := mineByStatus(all)
		if total := ours[models.PhotoStatusUploaded] + ours[models.PhotoStatusQueued]; total <= 2 {
			t.Errorf("this event has %d sweepable photos, so a limit of 2 truncated nothing", total)
		}
	})
}

// TestPhotoRepositoryTransitionGuard is the state machine, in the place it is
// actually enforced: the guard lives in the UPDATE's WHERE clause, not in Go.
func TestPhotoRepositoryTransitionGuard(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	pending := f.photo(t, models.PhotoStatusPending, 1)[0]

	if err := f.photos.MarkUploaded(ctx, pending.ID); err != nil {
		t.Fatalf("pending -> uploaded: %v", err)
	}
	if err := f.photos.MarkQueued(ctx, pending.ID); err != nil {
		t.Fatalf("uploaded -> queued: %v", err)
	}
	if err := f.photos.MarkCompleted(ctx, pending.ID, 2); err != nil {
		t.Fatalf("queued -> completed: %v", err)
	}

	completed, err := f.photos.FindByID(ctx, pending.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if completed.Status != models.PhotoStatusCompleted {
		t.Errorf("status = %s, want completed", completed.Status)
	}
	if completed.CompletedAt == nil {
		t.Error("no completion timestamp was recorded")
	}
	if completed.FacesDetected != 2 {
		t.Errorf("faces_detected = %d, want the 2 the result reported", completed.FacesDetected)
	}

	t.Run("completion is terminal", func(t *testing.T) {
		// The guarded UPDATE matches nothing and the caller is told, rather than
		// a read-then-write letting the second writer silently undo the first.
		if err := f.photos.MarkQueued(ctx, pending.ID); !errors.Is(err, interfaces.ErrIllegalTransition) {
			t.Errorf("err = %v, want ErrIllegalTransition", err)
		}
	})

	t.Run("a missing photo is not-found, not an illegal move", func(t *testing.T) {
		if err := f.photos.MarkUploaded(ctx, uuid.New()); !errors.Is(err, interfaces.ErrPhotoNotFound) {
			t.Errorf("err = %v, want ErrPhotoNotFound", err)
		}
	})

	t.Run("a failure records its code and keeps the object", func(t *testing.T) {
		failed := f.photo(t, models.PhotoStatusPending, 1)[0]

		if err := f.photos.MarkFailed(ctx, failed.ID, "unsupported_format"); err != nil {
			t.Fatalf("MarkFailed: %v", err)
		}

		found, err := f.photos.FindByID(ctx, failed.ID)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		if found.FailureCode != "unsupported_format" {
			t.Errorf("failure code = %q, want the reason it was given", found.FailureCode)
		}
		if found.ObjectKey == "" {
			t.Error("a failed photo lost its object reference, so the bytes can never be found or cleaned up")
		}
	})
}

// TestPhotoRepositoryCompletesAResultThatOvertookThePublish is the race that
// `uploaded -> completed` exists for, and the only way to reach it.
//
// The job is published before the status that records it is written, so a fast
// peer can answer while the row still reads uploaded. A completion refused there
// is refused permanently: the message has already been consumed, so nothing will
// deliver it again and the photo would sit unprocessed with the answer thrown
// away.
func TestPhotoRepositoryCompletesAResultThatOvertookThePublish(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photo := f.photo(t, models.PhotoStatusUploaded, 1)[0]

	if err := f.photos.MarkCompleted(ctx, photo.ID, 3); err != nil {
		t.Fatalf("uploaded -> completed: %v", err)
	}

	found, err := f.photos.FindByID(ctx, photo.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if found.Status != models.PhotoStatusCompleted {
		t.Errorf("status = %s, want completed", found.Status)
	}
	if found.FacesDetected != 3 {
		t.Errorf("faces_detected = %d, want the 3 the result reported — it is the only record of a photo with no matches but faces in it", found.FacesDetected)
	}
	if found.CompletedAt == nil {
		t.Error("no completion timestamp was recorded, so this terminal row reads as one still in flight")
	}
}

// TestPhotoRepositoryFailsFromEveryStateAResultCanArriveIn covers both starts a
// failure has, where the guard's own failure case covers only one.
//
// A result can fail before the publish is recorded — `uploaded`, the same race
// completion faces — or after it, in `queued`. Both go through one guarded write
// whose predecessor list is derived from the transition table, so a state
// missing from that list is a failure the peer reports and nobody can record.
func TestPhotoRepositoryFailsFromEveryStateAResultCanArriveIn(t *testing.T) {
	cases := []struct {
		name string
		from models.PhotoStatus
	}{
		{"a failure that overtook the publish", models.PhotoStatusUploaded},
		{"a failure after the publish", models.PhotoStatusQueued},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			ctx := context.Background()

			photo := f.photo(t, tc.from, 1)[0]

			if err := f.photos.MarkFailed(ctx, photo.ID, "unsupported_format"); err != nil {
				t.Fatalf("%s -> failed: %v", tc.from, err)
			}

			found, err := f.photos.FindByID(ctx, photo.ID)
			if err != nil {
				t.Fatalf("FindByID: %v", err)
			}
			if found.Status != models.PhotoStatusFailed {
				t.Errorf("status = %s, want failed", found.Status)
			}
			if found.FailureCode != "unsupported_format" {
				t.Errorf("failure_code = %q, want the reason it was given", found.FailureCode)
			}
			// Keeping the object is what makes a failed row investigable and, where
			// the reason is retryable, retryable: only the event delete removes it.
			if found.ObjectKey != photo.ObjectKey {
				t.Errorf("object_key = %q, want the uploaded object %q", found.ObjectKey, photo.ObjectKey)
			}
		})
	}
}

func TestPhotoRepositoryCreateBatchOfNothing(t *testing.T) {
	f := newFixture(t)

	// An empty batch is a no-op rather than an error: the caller has already
	// refused a batch with no photos, and reaching here means there is nothing
	// to write.
	if err := f.photos.CreateBatch(context.Background(), nil); err != nil {
		t.Errorf("CreateBatch(nil) = %v, want nil", err)
	}
}

// ---- PhotoFaceRepository ----

func TestPhotoFaceRepositoryReplacesRatherThanAppends(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusCompleted, 1)
	photoID := photos[0].ID
	alice, bob := uuid.New(), uuid.New()

	if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, []models.Match{
		{UserID: alice, Distance: 0.10},
		{UserID: bob, Distance: 0.40},
	}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}

	faces := f.matches(t, photoID)
	if len(faces) != 2 {
		t.Fatalf("stored %d faces, want 2", len(faces))
	}
	// Best first: the list is a ranking by distance, and a consumer that read it
	// in the other order would invert it.
	if faces[0].UserID != alice {
		t.Errorf("the ranking is not by ascending distance: %v", faces)
	}

	t.Run("a rerun is authoritative", func(t *testing.T) {
		// Bob is no longer reported, so he must not stay matched from the first
		// run: a replace, not an append, is what makes a reprocess mean anything.
		if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, []models.Match{{UserID: alice, Distance: 0.12}}); err != nil {
			t.Fatalf("ReplaceMatches: %v", err)
		}

		faces := f.matches(t, photoID)
		if len(faces) != 1 || faces[0].UserID != alice {
			t.Fatalf("stored %v, want only alice", faces)
		}
		if faces[0].Distance != 0.12 {
			t.Errorf("distance = %v, want the corrected 0.12", faces[0].Distance)
		}
	})

	t.Run("an empty result clears the photo", func(t *testing.T) {
		// "Processed, nothing found" is a completed photo with no matches, and it
		// has to remove what an earlier run stored.
		if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, nil); err != nil {
			t.Fatalf("ReplaceMatches: %v", err)
		}

		faces := f.matches(t, photoID)
		if len(faces) != 0 {
			t.Errorf("stored %v, want none", faces)
		}
	})

	t.Run("one user named twice does not break the upsert", func(t *testing.T) {
		// Nothing in the contract forbids it, and a single INSERT cannot touch
		// one row twice: Postgres refuses the whole statement with "ON CONFLICT
		// DO UPDATE command cannot affect row a second time". The first sighting
		// wins, because the list is a ranking.
		if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, []models.Match{
			{UserID: alice, Distance: 0.10},
			{UserID: alice, Distance: 0.90},
		}); err != nil {
			t.Fatalf("ReplaceMatches with a duplicate user: %v", err)
		}

		faces := f.matches(t, photoID)
		if len(faces) != 1 {
			t.Fatalf("stored %d rows for one user, want 1", len(faces))
		}
		if faces[0].Distance != 0.10 {
			t.Errorf("distance = %v, want the better of the two", faces[0].Distance)
		}
	})
}

// ---- photo content hash ----

// hashed inserts one photo carrying a content hash into the fixture's event.
func (f *fixture) hashed(t *testing.T, eventID uuid.UUID, hash string, status models.PhotoStatus) (models.Photo, error) {
	t.Helper()

	id := uuid.New()
	batch := uuid.New()
	photo := models.Photo{
		ID:            id,
		EventID:       eventID,
		Bucket:        "photo-bucket",
		ObjectKey:     "events/" + eventID.String() + "/" + id.String() + ".jpg",
		Status:        status,
		ContentSHA256: hash,
		BatchID:       &batch,
	}
	return photo, f.photos.CreateBatch(context.Background(), []models.Photo{photo})
}

// otherEvent is a second event, removed with everything it owns.
func (f *fixture) otherEvent(t *testing.T) uuid.UUID {
	t.Helper()

	event := models.Event{ID: uuid.New(), OwnerID: f.owner, Name: "repo-test-" + uuid.New().String()}
	if err := f.db.Create(&event).Error; err != nil {
		t.Fatalf("create the second event: %v", err)
	}
	t.Cleanup(func() { f.db.Exec("DELETE FROM events WHERE id = ?", event.ID) })
	return event.ID
}

func TestPhotoHashIsUniquePerEvent(t *testing.T) {
	f := newFixture(t)

	if _, err := f.hashed(t, f.event.ID, "h1", models.PhotoStatusPending); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	_, err := f.hashed(t, f.event.ID, "h1", models.PhotoStatusPending)
	if !errors.Is(err, gorm.ErrDuplicatedKey) {
		t.Fatalf("second insert error = %v, want gorm.ErrDuplicatedKey", err)
	}
}

func TestPhotoHashMayRepeatAcrossEvents(t *testing.T) {
	f := newFixture(t)

	if _, err := f.hashed(t, f.event.ID, "h1", models.PhotoStatusPending); err != nil {
		t.Fatalf("insert in the first event: %v", err)
	}
	if _, err := f.hashed(t, f.otherEvent(t), "h1", models.PhotoStatusPending); err != nil {
		t.Fatalf("insert in the second event: %v", err)
	}
}

func TestLegacyPhotosWithoutAHashDoNotCollide(t *testing.T) {
	f := newFixture(t)

	for range 2 {
		if _, err := f.hashed(t, f.event.ID, "", models.PhotoStatusPending); err != nil {
			t.Fatalf("insert without a hash: %v", err)
		}
	}
}

func TestAFailedPhotoReleasesItsHash(t *testing.T) {
	f := newFixture(t)

	first, err := f.hashed(t, f.event.ID, "h1", models.PhotoStatusPending)
	if err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if err := f.photos.MarkFailed(context.Background(), first.ID, "boom"); err != nil {
		t.Fatalf("MarkFailed: %v", err)
	}
	if _, err := f.hashed(t, f.event.ID, "h1", models.PhotoStatusPending); err != nil {
		t.Fatalf("re-insert after failure: %v", err)
	}
}

func TestFindByHashesSkipsFailedAndOtherEvents(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	kept, err := f.hashed(t, f.event.ID, "h1", models.PhotoStatusPending)
	if err != nil {
		t.Fatalf("seed h1: %v", err)
	}
	if _, err := f.hashed(t, f.event.ID, "h2", models.PhotoStatusFailed); err != nil {
		t.Fatalf("seed h2: %v", err)
	}
	if _, err := f.hashed(t, f.otherEvent(t), "h1", models.PhotoStatusPending); err != nil {
		t.Fatalf("seed h1 elsewhere: %v", err)
	}

	got, err := f.photos.FindByHashes(ctx, f.event.ID, []string{"h1", "h2"})
	if err != nil {
		t.Fatalf("FindByHashes: %v", err)
	}
	if len(got) != 1 || got[0].ID != kept.ID {
		t.Fatalf("FindByHashes = %+v, want only the pending h1 row %s", got, kept.ID)
	}
	if got[0].ContentSHA256 != "h1" || got[0].BatchID == nil || *got[0].BatchID != *kept.BatchID {
		t.Errorf("hash and batch id not read back: %+v", got[0])
	}

	none, err := f.photos.FindByHashes(ctx, f.event.ID, nil)
	if err != nil || none != nil {
		t.Errorf("FindByHashes(nil) = %v, %v, want nil, nil", none, err)
	}
}

func TestPhotoRepositoryFailPendingClaimsOnlyAPendingRow(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pending := f.photo(t, models.PhotoStatusPending, 1)[0]
	uploaded := f.photo(t, models.PhotoStatusUploaded, 1)[0]

	claimed, err := f.photos.FailPending(ctx, pending.ID, "hash_mismatch")
	if err != nil || !claimed {
		t.Fatalf("FailPending(pending) = %v, %v, want true, nil", claimed, err)
	}
	got, err := f.photos.FindByID(ctx, pending.ID)
	if err != nil || got.Status != models.PhotoStatusFailed || got.FailureCode != "hash_mismatch" {
		t.Errorf("claimed row = %+v, %v, want failed with hash_mismatch", got, err)
	}

	// A peer's confirmation got there first: the row must not be touched, and
	// the caller must be told so it leaves the peer's objects alone.
	claimed, err = f.photos.FailPending(ctx, uploaded.ID, "hash_mismatch")
	if err != nil || claimed {
		t.Fatalf("FailPending(uploaded) = %v, %v, want false, nil", claimed, err)
	}
	got, err = f.photos.FindByID(ctx, uploaded.ID)
	if err != nil || got.Status != models.PhotoStatusUploaded || got.FailureCode != "" {
		t.Errorf("unclaimed row = %+v, %v, want it left uploaded", got, err)
	}
}

func TestFailStalePendingIsGuarded(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	pending := f.photo(t, models.PhotoStatusPending, 1)[0]
	uploaded := f.photo(t, models.PhotoStatusUploaded, 1)[0]
	later := time.Now().Add(time.Hour)

	claimed, err := f.photos.FailStalePending(ctx, uploaded.ID, later, "upload_abandoned")
	if err != nil || claimed {
		t.Fatalf("FailStalePending(uploaded) = %v, %v, want false, nil", claimed, err)
	}
	touched, err := f.photos.TouchPending(ctx, uploaded.ID)
	if err != nil || touched {
		t.Fatalf("TouchPending(uploaded) = %v, %v, want false, nil", touched, err)
	}

	// Read back so the cutoff carries the stored precision.
	row, err := f.photos.FindByID(ctx, pending.ID)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	claimed, err = f.photos.FailStalePending(ctx, pending.ID, row.UpdatedAt, "upload_abandoned")
	if err != nil || claimed {
		t.Fatalf("FailStalePending(updated_at == cutoff) = %v, %v, want false, nil", claimed, err)
	}

	// A relink moves updated_at past a cutoff the row was older than.
	if err := f.db.Exec("UPDATE photos SET updated_at = now() - interval '2 days' WHERE id = ?", pending.ID).Error; err != nil {
		t.Fatalf("backdate: %v", err)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	if touched, err := f.photos.TouchPending(ctx, pending.ID); err != nil || !touched {
		t.Fatalf("TouchPending(pending) = %v, %v, want true, nil", touched, err)
	}
	claimed, err = f.photos.FailStalePending(ctx, pending.ID, cutoff, "upload_abandoned")
	if err != nil || claimed {
		t.Fatalf("FailStalePending(touched) = %v, %v, want false, nil", claimed, err)
	}

	claimed, err = f.photos.FailStalePending(ctx, pending.ID, later, "upload_abandoned")
	if err != nil || !claimed {
		t.Fatalf("FailStalePending(stale pending) = %v, %v, want true, nil", claimed, err)
	}
	got, err := f.photos.FindByID(ctx, pending.ID)
	if err != nil || got.Status != models.PhotoStatusFailed || got.FailureCode != "upload_abandoned" {
		t.Errorf("claimed row = %+v, %v, want failed with upload_abandoned", got, err)
	}
	got, err = f.photos.FindByID(ctx, uploaded.ID)
	if err != nil || got.Status != models.PhotoStatusUploaded {
		t.Errorf("unclaimed row = %+v, %v, want it left uploaded", got, err)
	}
}

// TestPhotoFaceRepositoryKeepsARowItDidNotWrite is the guard that lets a
// retroactive match survive the forward path.
//
// A user who registers after an event is matched to that event's already
// processed photos by a scan, which reaches this service as a presence and is
// applied additively — AddMatch, never ReplaceMatches. The forward result for
// that same photo was produced before the user registered, so it cannot name
// them: applying it again, as a redelivery or as a reprocess that reaches the
// same answer, must not delete a row it never wrote. What narrows the delete to
// the rows this path owns is `source`, and both directions of it are asserted
// here — a row the incoming list omits is still removed when a result wrote it,
// because otherwise a reprocess could never narrow a photo.
func TestPhotoFaceRepositoryKeepsARowItDidNotWrite(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusCompleted, 1)
	photoID := photos[0].ID
	alice, bob, carol := uuid.New(), uuid.New(), uuid.New()

	// The forward result, naming the two users it could know about.
	if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, []models.Match{
		{UserID: alice, Distance: 0.10},
		{UserID: bob, Distance: 0.40},
	}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}

	// Carol registers afterwards, and the scan finds her in this photo. The
	// presence is additive: nothing the result wrote is removed by it.
	if err := f.faces.AddMatch(ctx, photoID, f.event.ID, models.Match{UserID: carol, Distance: 0.30}); err != nil {
		t.Fatalf("AddMatch: %v", err)
	}

	t.Run("every row records the path that wrote it", func(t *testing.T) {
		// The column is the whole mechanism. Without it the two kinds of row are
		// indistinguishable, and the delete below has nothing to narrow on.
		byUser := facesByUser(f.matches(t, photoID))
		if len(byUser) != 3 {
			t.Fatalf("stored %d rows, want the result's two and the scan's one", len(byUser))
		}
		if got := byUser[carol].Source; got != "presence" {
			t.Errorf("the scan's row has source %q, want %q", got, "presence")
		}
		for _, userID := range []uuid.UUID{alice, bob} {
			if got := byUser[userID].Source; got != "result" {
				t.Errorf("the result's row for %s has source %q, want %q", userID, got, "result")
			}
		}
	})

	// The same result applied again — a redelivery, or a reprocess reaching the
	// same answer — names alice only. To this delete's WHERE clause a user the
	// rerun dropped and a user it could never have known about are otherwise one
	// case, and the source is what tells them apart.
	if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, []models.Match{
		{UserID: alice, Distance: 0.10},
	}); err != nil {
		t.Fatalf("ReplaceMatches: %v", err)
	}

	t.Run("a presence row the list cannot name survives", func(t *testing.T) {
		// Nothing else would put it back: the scan that wrote it has already run,
		// and the registration it came from happens once.
		faces := f.matches(t, photoID)
		byUser := facesByUser(faces)
		row, still := byUser[carol]
		if !still {
			t.Fatalf("stored %v, want the scan's row for carol", faces)
		}
		if row.Distance != 0.30 {
			t.Errorf("distance = %v, want the 0.30 the scan reported", row.Distance)
		}
		if row.Source != "presence" {
			t.Errorf("source = %q, want %q", row.Source, "presence")
		}
	})

	t.Run("a result row the list omits is still removed", func(t *testing.T) {
		// The other direction, and it is not decoration: a delete that removed
		// nothing would leave every user of every earlier run matched for ever,
		// which is what a replace exists to prevent.
		faces := f.matches(t, photoID)
		if _, present := facesByUser(faces)[bob]; present {
			t.Errorf("stored %v, want bob gone: the rerun no longer reports him", faces)
		}
	})
}

// TestPhotoFaceRepositoryAddsAMatch covers the write the presence path makes on
// its own: one match, added, with nothing else touched.
//
// It is the half of the pair that has no delete at all. A presence carries a
// single (photo, user, distance) and no ranking of the photo's other users, so a
// replace here would both erase the forward result's rows and have nothing to
// put in their place.
func TestPhotoFaceRepositoryAddsAMatch(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	photos := f.photo(t, models.PhotoStatusCompleted, 1)
	photoID := photos[0].ID
	carol := uuid.New()

	if err := f.faces.AddMatch(ctx, photoID, f.event.ID, models.Match{UserID: carol, Distance: 0.44}); err != nil {
		t.Fatalf("AddMatch: %v", err)
	}

	t.Run("one row, at the distance the scan reported", func(t *testing.T) {
		faces := f.matches(t, photoID)
		if len(faces) != 1 {
			t.Fatalf("stored %d rows, want the one match", len(faces))
		}
		if faces[0].UserID != carol || faces[0].Distance != 0.44 {
			t.Errorf("stored %v, want carol at 0.44", faces[0])
		}
		if faces[0].Source != "presence" {
			t.Errorf("source = %q, want %q — the row is what tells a later replace not to remove it", faces[0].Source, "presence")
		}
	})

	t.Run("a redelivered presence corrects the distance rather than adding a row", func(t *testing.T) {
		// At-least-once delivery, and the upsert is the whole of the idempotence:
		// (photo_id, user_id) is the identity of a match, so the same presence
		// arriving twice leaves one row holding the newer distance.
		if err := f.faces.AddMatch(ctx, photoID, f.event.ID, models.Match{UserID: carol, Distance: 0.31}); err != nil {
			t.Fatalf("AddMatch: %v", err)
		}

		faces := f.matches(t, photoID)
		if len(faces) != 1 {
			t.Fatalf("stored %d rows for one pair, want 1", len(faces))
		}
		if faces[0].Distance != 0.31 {
			t.Errorf("distance = %v, want the corrected 0.31", faces[0].Distance)
		}
	})

	t.Run("a presence about a user a result already matched leaves the row the result's", func(t *testing.T) {
		// The row keeps the provenance of the path that wrote it, and that is the
		// safe direction: relabelling it here would make it immune to the very
		// delete that keeps a reprocess meaningful, while the presence adds nothing
		// the row does not already hold.
		dan := uuid.New()
		if err := f.faces.ReplaceMatches(ctx, photoID, f.event.ID, []models.Match{{UserID: dan, Distance: 0.20}}); err != nil {
			t.Fatalf("ReplaceMatches: %v", err)
		}
		if err := f.faces.AddMatch(ctx, photoID, f.event.ID, models.Match{UserID: dan, Distance: 0.18}); err != nil {
			t.Fatalf("AddMatch: %v", err)
		}

		row := facesByUser(f.matches(t, photoID))[dan]
		if row.Source != "result" {
			t.Errorf("source = %q, want %q", row.Source, "result")
		}
		if row.Distance != 0.18 {
			t.Errorf("distance = %v, want the corrected 0.18", row.Distance)
		}
	})
}

// facesByUser keys a photo's stored rows by the user they match, so an
// assertion names a user rather than a position in the distance ranking.
func facesByUser(faces []models.PhotoFace) map[uuid.UUID]models.PhotoFace {
	byUser := make(map[uuid.UUID]models.PhotoFace, len(faces))
	for _, face := range faces {
		byUser[face.UserID] = face
	}
	return byUser
}
