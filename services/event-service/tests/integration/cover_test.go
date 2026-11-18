package integration_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/migrations"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
	"gorm.io/gorm"
)

// TestMigrate00003GivesExistingEventsNoCover is the upgrade a deployed database
// takes: events already exist and each has to read as having no cover. The Down
// runs too, since nothing else ever executes it.
func TestMigrate00003GivesExistingEventsNoCover(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithTableName(database.MigrationsTable))
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	if _, err := provider.UpTo(ctx, 2); err != nil {
		t.Fatalf("UpTo(2) error = %v, want nil", err)
	}

	eventID := uuid.NewString()
	if _, err := db.ExecContext(ctx,
		"INSERT INTO events (id, owner_id, name) VALUES ($1, $2, 'before covers')", eventID, uuid.NewString()); err != nil {
		t.Fatalf("insert event: %v", err)
	}

	if _, err := provider.UpTo(ctx, 3); err != nil {
		t.Fatalf("UpTo(3) over an existing event error = %v, want nil", err)
	}

	var bucket, key string
	if err := db.QueryRowContext(ctx, "SELECT cover_bucket, cover_key FROM events WHERE id = $1", eventID).Scan(&bucket, &key); err != nil {
		t.Fatalf("read the cover columns: %v", err)
	}
	if bucket != "" || key != "" {
		t.Errorf("cover = (%q, %q), want both empty", bucket, key)
	}

	if _, err := provider.DownTo(ctx, 2); err != nil {
		t.Fatalf("DownTo(2) error = %v, want nil", err)
	}

	var columns int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'events' AND column_name IN ('cover_bucket', 'cover_key')`).
		Scan(&columns); err != nil {
		t.Fatalf("read the columns: %v", err)
	}
	if columns != 0 {
		t.Errorf("%d cover columns survived the Down, want 0", columns)
	}
}

func TestMigrate00005CreatesCoverObjectsAndItsDownRemovesThem(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithTableName(database.MigrationsTable))
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	if _, err := provider.UpTo(ctx, 5); err != nil {
		t.Fatalf("UpTo(5) error = %v, want nil", err)
	}

	// No foreign key: a row names an event that does not exist, as one does once
	// its event has been deleted.
	if _, err := db.ExecContext(ctx,
		`INSERT INTO cover_objects (id, event_id, bucket, object_key, delete_after)
		 VALUES ($1, $2, 'b', 'k', now())`, uuid.NewString(), uuid.NewString()); err != nil {
		t.Fatalf("insert a row for an event that does not exist: %v", err)
	}

	var indexes int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM pg_indexes
		 WHERE schemaname = current_schema() AND tablename = 'cover_objects'
		   AND indexdef LIKE '%(delete_after)%'`).Scan(&indexes); err != nil {
		t.Fatalf("read the indexes: %v", err)
	}
	if indexes != 1 {
		t.Errorf("%d indexes on delete_after, want 1", indexes)
	}

	if _, err := provider.DownTo(ctx, 4); err != nil {
		t.Fatalf("DownTo(4) error = %v, want nil", err)
	}

	var exists bool
	if err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = current_schema() AND tablename = 'cover_objects')").
		Scan(&exists); err != nil {
		t.Fatalf("look up the table: %v", err)
	}
	if exists {
		t.Error("cover_objects survived the Down")
	}
}

// storedCover reads the columns directly: the point of these tests is what the
// row holds, not what a model says it holds.
func (f *fixture) storedCover(t *testing.T) (bucket, key string) {
	t.Helper()

	row := f.db.Raw("SELECT cover_bucket, cover_key FROM events WHERE id = ?", f.event.ID).Row()
	if err := row.Scan(&bucket, &key); err != nil {
		t.Fatalf("read the cover columns: %v", err)
	}
	return bucket, key
}

// coverRows reads this test's rows of cover_objects, and removes them afterwards:
// nothing cascades to them, by design.
func (f *fixture) coverRows(t *testing.T) []models.CoverObject {
	t.Helper()

	var rows []models.CoverObject
	if err := f.db.Where("event_id = ?", f.event.ID).Find(&rows).Error; err != nil {
		t.Fatalf("read cover_objects: %v", err)
	}
	return rows
}

// cleanCoverRows registers the removal of everything this event left behind.
func (f *fixture) cleanCoverRows(t *testing.T) {
	t.Helper()

	t.Cleanup(func() {
		if err := f.db.Exec("DELETE FROM cover_objects WHERE event_id = ?", f.event.ID).Error; err != nil {
			t.Errorf("clean up cover_objects: %v", err)
		}
	})
}

// upload records a pending upload through the repository, valid for an hour.
func (f *fixture) upload(t *testing.T) (uuid.UUID, string) {
	t.Helper()

	id := uuid.New()
	key := objectkey.Cover(f.event.ID, id)
	err := f.events.CreateCoverUpload(context.Background(), models.CoverObject{
		ID: id, EventID: f.event.ID, Bucket: "cover-bucket", ObjectKey: key,
	}, time.Hour)
	if err != nil {
		t.Fatalf("CreateCoverUpload: %v", err)
	}
	return id, key
}

// setCover puts a confirmed cover on the event directly.
func (f *fixture) setCover(t *testing.T, bucket, key string) {
	t.Helper()

	if err := f.db.Exec("UPDATE events SET cover_bucket = ?, cover_key = ? WHERE id = ?", bucket, key, f.event.ID).Error; err != nil {
		t.Fatalf("set the cover: %v", err)
	}
}

// waitUntilBlockedBy returns once Postgres reports a session waiting on holder's
// locks, which is the evidence a sleep cannot give.
func (f *fixture) waitUntilBlockedBy(t *testing.T, holder *gorm.DB) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), lockTestDeadline)
	defer cancel()
	pid := holderPID(ctx, t, holder)
	for ctx.Err() == nil {
		var blocked int64
		err := f.db.WithContext(ctx).Raw("SELECT count(*) FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid))", pid).Scan(&blocked).Error
		if err != nil {
			t.Fatalf("read the blocked sessions: %v", err)
		}
		if blocked > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("nothing ever waited on the holder's lock")
}

// waitUntilBlockedWhileLive is waitUntilBlockedBy for a test about expiry: one
// statement sees the waiting session and the row still live, so the two facts
// cannot be read either side of the moment the row falls due.
func (f *fixture) waitUntilBlockedWhileLive(t *testing.T, holder *gorm.DB, id uuid.UUID) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), lockTestDeadline)
	defer cancel()
	pid := holderPID(ctx, t, holder)
	for ctx.Err() == nil {
		var seen struct{ Blocked, Live bool }
		err := f.db.WithContext(ctx).Raw(`
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid))) AS blocked,
			       delete_after > clock_timestamp() AS live
			FROM cover_objects WHERE id = ?`, pid, id).Scan(&seen).Error
		if err != nil {
			t.Fatalf("read the blocked sessions: %v", err)
		}
		if seen.Blocked && seen.Live {
			return
		}
		if !seen.Live {
			t.Fatal("the row fell due before the promotion was waiting on it")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("nothing ever waited on the holder's lock")
}

// holderPID names the session holding a test's lock.
func holderPID(ctx context.Context, t *testing.T, holder *gorm.DB) int {
	t.Helper()

	var pid int
	if err := holder.WithContext(ctx).Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
		t.Fatalf("read the holder's pid: %v", err)
	}
	return pid
}

// dbNow reads the database's clock as it is now, not as the transaction began.
func (f *fixture) dbNow(t *testing.T) time.Time {
	t.Helper()

	var now time.Time
	if err := f.db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatalf("read the clock: %v", err)
	}
	return now
}

// wantDueBetween checks the deadline of the one row naming key.
func (f *fixture) wantDueBetween(t *testing.T, key string, earliest, latest time.Time) {
	t.Helper()

	var row models.CoverObject
	if err := f.db.Take(&row, "object_key = ?", key).Error; err != nil {
		t.Fatalf("read the row for %q: %v", key, err)
	}
	if row.DeleteAfter.Before(earliest) || row.DeleteAfter.After(latest) {
		t.Errorf("delete_after = %v, want it between %v and %v", row.DeleteAfter, earliest, latest)
	}
}

// lockTestDeadline bounds every wait in the lock tests, so a stalled query fails
// its test and lets the cleanup release the lock.
const lockTestDeadline = 10 * time.Second

// resultOf waits for a worker's answer, for no longer than lockTestDeadline.
func resultOf[T any](t *testing.T, results <-chan T) T {
	t.Helper()

	select {
	case result := <-results:
		return result
	case <-time.After(lockTestDeadline):
		t.Fatal("the worker never answered")
		panic("unreachable")
	}
}

func TestCreateCoverUploadFallsDueAfterItsLifetime(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	id, _ := f.upload(t)

	var seconds float64
	if err := f.db.Raw("SELECT extract(epoch FROM delete_after - now()) FROM cover_objects WHERE id = ?", id).
		Scan(&seconds).Error; err != nil {
		t.Fatalf("read delete_after: %v", err)
	}
	if seconds < 3590 || seconds > 3600 {
		t.Errorf("the row falls due in %.0fs, want an hour", seconds)
	}
}

func TestFindCoverUploadAnswersOnlyThisEventsUnexpiredRow(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	id, key := f.upload(t)

	found, err := f.events.FindCoverUpload(ctx, f.event.ID, id)
	if err != nil {
		t.Fatalf("FindCoverUpload: %v", err)
	}
	if found.ObjectKey != key || found.Bucket != "cover-bucket" {
		t.Errorf("found %+v", found)
	}

	if _, err := f.events.FindCoverUpload(ctx, uuid.New(), id); !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Errorf("another event's lookup: err = %v, want ErrCoverUploadNotFound", err)
	}

	if err := f.db.Exec("UPDATE cover_objects SET delete_after = now() - interval '1 second' WHERE id = ?", id).Error; err != nil {
		t.Fatalf("expire the row: %v", err)
	}
	if _, err := f.events.FindCoverUpload(ctx, f.event.ID, id); !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Errorf("an expired row: err = %v, want ErrCoverUploadNotFound", err)
	}
}

func TestRefuseCoverUploadEndsTheUploadAndKeepsItsDeadline(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	refused, key := f.upload(t)
	other, _ := f.upload(t)
	var before models.CoverObject
	if err := f.db.Take(&before, "id = ?", refused).Error; err != nil {
		t.Fatalf("read the row: %v", err)
	}

	if err := f.events.RefuseCoverUpload(ctx, uuid.New(), refused); err != nil {
		t.Fatalf("RefuseCoverUpload for another event: %v", err)
	}
	if _, err := f.events.FindCoverUpload(ctx, f.event.ID, refused); err != nil {
		t.Fatalf("another event's call refused the upload: %v", err)
	}

	if err := f.events.RefuseCoverUpload(ctx, f.event.ID, refused); err != nil {
		t.Fatalf("RefuseCoverUpload: %v", err)
	}

	if _, err := f.events.FindCoverUpload(ctx, f.event.ID, refused); !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Errorf("the refused upload: err = %v, want ErrCoverUploadNotFound", err)
	}
	if err := f.events.PromoteCover(ctx, f.event.ID, refused, time.Hour); !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Errorf("promoting the refused upload: err = %v, want ErrCoverUploadNotFound", err)
	}
	var after models.CoverObject
	if err := f.db.Take(&after, "object_key = ?", key).Error; err != nil {
		t.Fatalf("the sweep needs a row to find the object: %v", err)
	}
	if !after.DeleteAfter.Equal(before.DeleteAfter) {
		t.Errorf("delete_after moved from %v to %v", before.DeleteAfter, after.DeleteAfter)
	}
	if _, err := f.events.FindCoverUpload(ctx, f.event.ID, other); err != nil {
		t.Errorf("another upload was refused with it: %v", err)
	}
}

func TestPromoteCoverSchedulesTheOldCoverAndRemovesTheUploadRow(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	oldKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", oldKey)
	id, key := f.upload(t)

	before := f.dbNow(t)
	if err := f.events.PromoteCover(ctx, f.event.ID, id, time.Hour); err != nil {
		t.Fatalf("PromoteCover: %v", err)
	}
	after := f.dbNow(t)

	if bucket, live := f.storedCover(t); bucket != "cover-bucket" || live != key {
		t.Errorf("the row holds (%q, %q), want (cover-bucket, %q)", bucket, live, key)
	}
	rows := f.coverRows(t)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one for the old cover", rows)
	}
	if rows[0].ID == id || rows[0].Bucket != "older-bucket" || rows[0].ObjectKey != oldKey {
		t.Errorf("old cover's row = %+v", rows[0])
	}
	f.wantDueBetween(t, oldKey, before.Add(time.Hour), after.Add(time.Hour))
}

// A link can be signed while a promotion queues for the event, so the wait counts
// from when the promotion won the lock, not from when its transaction began.
func TestAPromotionThatWaitedForTheEventCountsRetentionFromWinningIt(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	oldKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", oldKey)
	id, _ := f.upload(t)
	holder := f.db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := holder.Exec("SELECT id FROM events WHERE id = ? FOR UPDATE", f.event.ID).Error; err != nil {
		t.Fatalf("hold the event: %v", err)
	}

	promoted := make(chan error, 1)
	go func() { promoted <- f.events.PromoteCover(context.Background(), f.event.ID, id, time.Hour) }()
	f.waitUntilBlockedBy(t, holder)
	released := f.dbNow(t)
	if err := holder.Commit().Error; err != nil {
		t.Fatalf("release the event: %v", err)
	}

	if err := resultOf(t, promoted); err != nil {
		t.Fatalf("PromoteCover: %v", err)
	}
	f.wantDueBetween(t, oldKey, released.Add(time.Hour), f.dbNow(t).Add(time.Hour))
}

func TestADeleteThatWaitedForTheEventCountsRetentionFromWinningIt(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	liveKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", liveKey)
	holder := f.db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := holder.Exec("SELECT id FROM events WHERE id = ? FOR UPDATE", f.event.ID).Error; err != nil {
		t.Fatalf("hold the event: %v", err)
	}

	deleted := make(chan error, 1)
	go func() {
		_, err := f.events.Delete(context.Background(), f.event.ID, time.Hour)
		deleted <- err
	}()
	f.waitUntilBlockedBy(t, holder)
	released := f.dbNow(t)
	if err := holder.Commit().Error; err != nil {
		t.Fatalf("release the event: %v", err)
	}

	if err := resultOf(t, deleted); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	f.wantDueBetween(t, liveKey, released.Add(time.Hour), f.dbNow(t).Add(time.Hour))
}

func TestPromoteCoverOfAFirstCoverSchedulesNothing(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	id, key := f.upload(t)

	if err := f.events.PromoteCover(context.Background(), f.event.ID, id, time.Hour); err != nil {
		t.Fatalf("PromoteCover: %v", err)
	}

	if _, live := f.storedCover(t); live != key {
		t.Errorf("cover key = %q, want %q", live, key)
	}
	if rows := f.coverRows(t); len(rows) != 0 {
		t.Errorf("rows = %+v, want none", rows)
	}
}

func TestPromoteCoverAgainChangesNothing(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	f.setCover(t, "older-bucket", objectkey.Cover(f.event.ID, uuid.New()))
	id, key := f.upload(t)

	for range 2 {
		if err := f.events.PromoteCover(ctx, f.event.ID, id, time.Hour); err != nil {
			t.Fatalf("PromoteCover: %v", err)
		}
	}

	if _, live := f.storedCover(t); live != key {
		t.Errorf("cover key = %q, want %q", live, key)
	}
	if rows := f.coverRows(t); len(rows) != 1 {
		t.Errorf("rows = %+v, want only the old cover's", rows)
	}
}

func TestAnExpiredRowCannotBePromoted(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	oldKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", oldKey)
	id, _ := f.upload(t)
	if err := f.db.Exec("UPDATE cover_objects SET delete_after = now() - interval '1 second' WHERE id = ?", id).Error; err != nil {
		t.Fatalf("expire the row: %v", err)
	}

	err := f.events.PromoteCover(context.Background(), f.event.ID, id, time.Hour)

	if !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Fatalf("err = %v, want ErrCoverUploadNotFound", err)
	}
	if bucket, key := f.storedCover(t); bucket != "older-bucket" || key != oldKey {
		t.Errorf("the row holds (%q, %q), want the old cover", bucket, key)
	}
	if rows := f.coverRows(t); len(rows) != 1 || rows[0].ID != id {
		t.Errorf("rows = %+v, want the expired upload's alone", rows)
	}
}

// The clock is read when the lock is won. A promotion that queued behind another
// before the row expired would otherwise pass on its transaction's start time,
// after the sweep may already have removed the object.
func TestAPromotionThatOutwaitsTheRowsExpiryIsRefused(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	id, _ := f.upload(t)

	holder := f.db.Begin()
	// Runs before the row cleanup, which a failed test would otherwise block.
	t.Cleanup(func() { holder.Rollback() })
	if err := holder.Exec("SELECT id FROM events WHERE id = ? FOR UPDATE", f.event.ID).Error; err != nil {
		t.Fatalf("hold the event: %v", err)
	}

	promoted := make(chan error, 1)
	go func() { promoted <- f.events.PromoteCover(context.Background(), f.event.ID, id, time.Hour) }()
	f.waitUntilBlockedBy(t, holder)

	if err := f.db.Exec("UPDATE cover_objects SET delete_after = clock_timestamp() WHERE id = ?", id).Error; err != nil {
		t.Fatalf("expire the row: %v", err)
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatalf("release the event: %v", err)
	}

	if err := resultOf(t, promoted); !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Fatalf("err = %v, want ErrCoverUploadNotFound", err)
	}
	if _, key := f.storedCover(t); key != "" {
		t.Errorf("cover key = %q, want none", key)
	}
}

// A lock released without a write makes Postgres skip its re-check of the WHERE, so
// a sweep that held the row while it expired must still stop the promotion.
func TestAPromotionQueuedOnTheUploadRowPastItsExpiryIsRefused(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	id, _ := f.upload(t)
	if err := f.db.Exec("UPDATE cover_objects SET delete_after = clock_timestamp() + interval '3 seconds' WHERE id = ?", id).Error; err != nil {
		t.Fatalf("shorten the row: %v", err)
	}

	holder := f.db.Begin()
	// Runs before the row cleanup, which a failed test would otherwise block.
	t.Cleanup(func() { holder.Rollback() })
	if err := holder.Exec("SELECT id FROM cover_objects WHERE id = ? FOR UPDATE", id).Error; err != nil {
		t.Fatalf("hold the row: %v", err)
	}

	promoted := make(chan error, 1)
	go func() { promoted <- f.events.PromoteCover(context.Background(), f.event.ID, id, time.Hour) }()
	// The promotion has to be queued while the row is live, or this proves nothing.
	f.waitUntilBlockedWhileLive(t, holder, id)

	ctx, cancel := context.WithTimeout(context.Background(), lockTestDeadline)
	defer cancel()
	for {
		var due bool
		if err := f.db.WithContext(ctx).Raw("SELECT delete_after <= clock_timestamp() FROM cover_objects WHERE id = ?", id).Scan(&due).Error; err != nil {
			t.Fatalf("read the row: %v", err)
		}
		if due {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatalf("release the row: %v", err)
	}

	if err := resultOf(t, promoted); !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Fatalf("err = %v, want ErrCoverUploadNotFound", err)
	}
	if _, key := f.storedCover(t); key != "" {
		t.Errorf("cover key = %q, want none", key)
	}
}

func TestPromoteCoverRefusesAnotherEventsUpload(t *testing.T) {
	f := newFixture(t)
	other := newFixture(t)
	f.cleanCoverRows(t)
	id, _ := f.upload(t)

	err := other.events.PromoteCover(context.Background(), other.event.ID, id, time.Hour)

	if !errors.Is(err, interfaces.ErrCoverUploadNotFound) {
		t.Fatalf("err = %v, want ErrCoverUploadNotFound", err)
	}
	if _, key := other.storedCover(t); key != "" {
		t.Errorf("cover key = %q, want none", key)
	}
}

func TestPromoteCoverOfADeletedEventLeavesTheRowForTheSweep(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	id, _ := f.upload(t)
	if _, err := f.events.Delete(ctx, f.event.ID, time.Hour); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	err := f.events.PromoteCover(ctx, f.event.ID, id, time.Hour)

	if !errors.Is(err, interfaces.ErrEventNotFound) {
		t.Fatalf("err = %v, want ErrEventNotFound", err)
	}
	if rows := f.coverRows(t); len(rows) != 1 || rows[0].ID != id {
		t.Errorf("rows = %+v, want the upload's", rows)
	}
}

// Whichever commits last is the cover, and every other object is scheduled: the
// original cover and each upload that was live for a moment.
func TestConcurrentCompletionsLeaveOneLiveCoverAndScheduleTheRest(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	oldKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", oldKey)

	const racers = 8
	ids := make([]uuid.UUID, racers)
	keys := make([]string, racers)
	for i := range racers {
		ids[i], keys[i] = f.upload(t)
	}

	failures := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Go(func() { failures[i] = f.events.PromoteCover(ctx, f.event.ID, ids[i], time.Hour) })
	}
	wg.Wait()

	for i, err := range failures {
		if err != nil {
			t.Fatalf("racer %d: %v", i, err)
		}
	}

	_, live := f.storedCover(t)
	if !slices.Contains(keys, live) {
		t.Fatalf("the live cover %q is none of the uploads", live)
	}

	rows := f.coverRows(t)
	scheduled := make([]string, 0, len(rows))
	for _, row := range rows {
		if slices.Contains(ids, row.ID) {
			t.Errorf("upload row %s survived its promotion", row.ID)
		}
		scheduled = append(scheduled, row.ObjectKey)
	}
	want := []string{oldKey}
	for _, key := range keys {
		if key != live {
			want = append(want, key)
		}
	}
	slices.Sort(scheduled)
	slices.Sort(want)
	if !slices.Equal(scheduled, want) {
		t.Errorf("scheduled %v, want every object but the live one: %v", scheduled, want)
	}
	if slices.Contains(scheduled, live) {
		t.Errorf("the live cover %q is scheduled for deletion", live)
	}
}

func TestConcurrentCompletionsOfOneUploadPromoteItOnce(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	oldKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", oldKey)
	id, key := f.upload(t)

	const racers = 8
	failures := make([]error, racers)
	var wg sync.WaitGroup
	for i := range racers {
		wg.Go(func() { failures[i] = f.events.PromoteCover(ctx, f.event.ID, id, time.Hour) })
	}
	wg.Wait()

	for i, err := range failures {
		if err != nil {
			t.Errorf("racer %d: %v", i, err)
		}
	}
	if _, live := f.storedCover(t); live != key {
		t.Errorf("cover key = %q, want %q", live, key)
	}
	if rows := f.coverRows(t); len(rows) != 1 || rows[0].ObjectKey != oldKey {
		t.Errorf("rows = %+v, want one for the old cover", rows)
	}
}

func TestCoverRowsSurviveTheirEventsDelete(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	liveKey := objectkey.Cover(f.event.ID, uuid.New())
	f.setCover(t, "older-bucket", liveKey)
	id, key := f.upload(t)

	before := f.dbNow(t)
	cover, err := f.events.Delete(ctx, f.event.ID, time.Hour)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	after := f.dbNow(t)

	if cover.Bucket != "older-bucket" || cover.Key != liveKey {
		t.Errorf("Delete returned cover %+v, want the one the row held", cover)
	}
	rows := f.coverRows(t)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the pending upload's and the deleted cover's", rows)
	}
	if !slices.ContainsFunc(rows, func(row models.CoverObject) bool { return row.ID == id && row.ObjectKey == key }) {
		t.Errorf("rows = %+v, want the pending upload's kept", rows)
	}
	f.wantDueBetween(t, liveKey, before.Add(time.Hour), after.Add(time.Hour))
}

func TestDeleteOfAnEventWithNoCoverSchedulesNothing(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)

	if _, err := f.events.Delete(context.Background(), f.event.ID, time.Hour); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if rows := f.coverRows(t); len(rows) != 0 {
		t.Errorf("rows = %+v, want none", rows)
	}
}

func TestADeferredRowLeavesTheSweepUntilItsRetryAndThenQueuesBehindOthers(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	failed, _ := f.upload(t)
	waiting, _ := f.upload(t)
	if err := f.db.Exec("UPDATE cover_objects SET delete_after = now() - interval '3 hours' WHERE id = ?", failed).Error; err != nil {
		t.Fatalf("age the failed row: %v", err)
	}
	if err := f.db.Exec("UPDATE cover_objects SET delete_after = now() - interval '1 hour' WHERE id = ?", waiting).Error; err != nil {
		t.Fatalf("age the waiting row: %v", err)
	}
	var before models.CoverObject
	if err := f.db.Take(&before, "id = ?", failed).Error; err != nil {
		t.Fatalf("read the row: %v", err)
	}

	deferring := f.dbNow(t)
	if err := f.events.DeferCoverObject(ctx, failed, time.Hour); err != nil {
		t.Fatalf("DeferCoverObject: %v", err)
	}
	deferred := f.dbNow(t)

	listed := func() []uuid.UUID {
		t.Helper()
		due, err := f.events.ListDueCoverObjects(ctx, 100)
		if err != nil {
			t.Fatalf("ListDueCoverObjects: %v", err)
		}
		ids := make([]uuid.UUID, 0, len(due))
		for _, row := range due {
			if row.EventID == f.event.ID {
				ids = append(ids, row.ID)
			}
		}
		return ids
	}
	if got := listed(); !slices.Equal(got, []uuid.UUID{waiting}) {
		t.Errorf("due while held back = %v, want only %v", got, waiting)
	}
	var after models.CoverObject
	if err := f.db.Take(&after, "id = ?", failed).Error; err != nil {
		t.Fatalf("read the row: %v", err)
	}
	if !after.DeleteAfter.Equal(before.DeleteAfter) {
		t.Errorf("delete_after moved from %v to %v", before.DeleteAfter, after.DeleteAfter)
	}
	if after.RetryAfter == nil || after.RetryAfter.Before(deferring.Add(time.Hour)) || after.RetryAfter.After(deferred.Add(time.Hour)) {
		t.Errorf("retry_after = %v, want an hour after %v", after.RetryAfter, deferring)
	}

	if err := f.db.Exec("UPDATE cover_objects SET retry_after = now() - interval '1 minute' WHERE id = ?", failed).Error; err != nil {
		t.Fatalf("let the delay pass: %v", err)
	}
	if got := listed(); !slices.Equal(got, []uuid.UUID{waiting, failed}) {
		t.Errorf("due after the delay = %v, want the retried row behind %v", got, waiting)
	}
}

func TestListDueCoverObjectsIsBoundedOldestFirstAndSkipsThePending(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	pending, _ := f.upload(t)

	var oldest, middle, newest uuid.UUID
	for _, age := range []string{"3 hours", "2 hours", "1 hour"} {
		id, _ := f.upload(t)
		if err := f.db.Exec("UPDATE cover_objects SET delete_after = now() - ?::interval WHERE id = ?", age, id).Error; err != nil {
			t.Fatalf("age the row: %v", err)
		}
		switch age {
		case "3 hours":
			oldest = id
		case "2 hours":
			middle = id
		default:
			newest = id
		}
	}

	due, err := f.events.ListDueCoverObjects(ctx, 2)
	if err != nil {
		t.Fatalf("ListDueCoverObjects: %v", err)
	}
	if len(due) != 2 || due[0].ID != oldest || due[1].ID != middle {
		t.Errorf("due = %+v, want the two oldest in order", due)
	}

	all, err := f.events.ListDueCoverObjects(ctx, 100)
	if err != nil {
		t.Fatalf("ListDueCoverObjects: %v", err)
	}
	if slices.ContainsFunc(all, func(row models.CoverObject) bool { return row.ID == pending }) {
		t.Error("a row that is not due was listed")
	}
	if len(all) != 3 || all[0].ID != oldest || all[1].ID != middle || all[2].ID != newest {
		t.Errorf("due = %+v, want all three in order", all)
	}
}

func TestCheckDueCoverObject(t *testing.T) {
	expire := func(t *testing.T, f *fixture, id uuid.UUID) {
		t.Helper()
		if err := f.db.Exec("UPDATE cover_objects SET delete_after = now() - interval '1 second' WHERE id = ?", id).Error; err != nil {
			t.Fatalf("expire the row: %v", err)
		}
	}

	t.Run("a due row whose key no event serves", func(t *testing.T) {
		f := newFixture(t)
		f.cleanCoverRows(t)
		id, _ := f.upload(t)
		expire(t, f, id)

		due, live, err := f.events.CheckDueCoverObject(context.Background(), id)
		if err != nil || !due || live {
			t.Errorf("= (%v, %v, %v), want (true, false, nil)", due, live, err)
		}
	})

	t.Run("a due row whose key some event serves", func(t *testing.T) {
		f := newFixture(t)
		f.cleanCoverRows(t)
		id, key := f.upload(t)
		expire(t, f, id)
		f.setCover(t, "cover-bucket", key)

		due, live, err := f.events.CheckDueCoverObject(context.Background(), id)
		if err != nil || !due || !live {
			t.Errorf("= (%v, %v, %v), want (true, true, nil)", due, live, err)
		}
	})

	t.Run("a row not yet due", func(t *testing.T) {
		f := newFixture(t)
		f.cleanCoverRows(t)
		id, _ := f.upload(t)

		due, _, err := f.events.CheckDueCoverObject(context.Background(), id)
		if err != nil || due {
			t.Errorf("= (%v, %v), want (false, nil)", due, err)
		}
	})

	t.Run("a row already gone", func(t *testing.T) {
		f := newFixture(t)

		due, _, err := f.events.CheckDueCoverObject(context.Background(), uuid.New())
		if err != nil || due {
			t.Errorf("= (%v, %v), want (false, nil)", due, err)
		}
	})

	// A promotion that read the row before it fell due may still commit. The sweep
	// has to wait for that answer rather than delete the object beneath it.
	t.Run("waits for a promotion holding the row", func(t *testing.T) {
		f := newFixture(t)
		f.cleanCoverRows(t)
		id, _ := f.upload(t)
		expire(t, f, id)

		holder := f.db.Begin()
		// Runs before the row cleanup, which a failed test would otherwise block.
		t.Cleanup(func() { holder.Rollback() })
		if err := holder.Exec("SELECT id FROM cover_objects WHERE id = ? FOR UPDATE", id).Error; err != nil {
			t.Fatalf("hold the row: %v", err)
		}
		if err := holder.Exec("DELETE FROM cover_objects WHERE id = ?", id).Error; err != nil {
			t.Fatalf("delete the row: %v", err)
		}

		type answer struct {
			due bool
			err error
		}
		checked := make(chan answer, 1)
		go func() {
			due, _, err := f.events.CheckDueCoverObject(context.Background(), id)
			checked <- answer{due, err}
		}()

		f.waitUntilBlockedBy(t, holder)
		if err := holder.Commit().Error; err != nil {
			t.Fatalf("commit: %v", err)
		}

		if got := resultOf(t, checked); got.err != nil || got.due {
			t.Errorf("= %+v, want the row no longer due", got)
		}
	})
}

func TestDeleteCoverObjectIsANoOpTheSecondTime(t *testing.T) {
	f := newFixture(t)
	f.cleanCoverRows(t)
	ctx := context.Background()
	id, _ := f.upload(t)

	for range 2 {
		if err := f.events.DeleteCoverObject(ctx, id); err != nil {
			t.Fatalf("DeleteCoverObject: %v", err)
		}
	}
	if rows := f.coverRows(t); len(rows) != 0 {
		t.Errorf("rows = %+v, want none", rows)
	}
}
