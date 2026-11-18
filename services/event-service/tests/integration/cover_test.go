package integration_test

import (
	"context"
	"sync"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/objectkey"
	"github.com/creative-computing-society/smartdrive/services/event-service/migrations"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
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

// storedCover reads the columns directly: the point of the swap tests is what the
// row holds, not what a model says it holds.
func (f *fixture) storedCover(t *testing.T) (bucket, key string) {
	t.Helper()

	row := f.db.Raw("SELECT cover_bucket, cover_key FROM events WHERE id = ?", f.event.ID).Row()
	if err := row.Scan(&bucket, &key); err != nil {
		t.Fatalf("read the cover columns: %v", err)
	}
	return bucket, key
}

func TestSwapCoverMovesTheCoverOnlyFromTheExpectedKey(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	slotA, slotB := objectkey.CoverA(f.event.ID), objectkey.CoverB(f.event.ID)

	if bucket, key := f.storedCover(t); bucket != "" || key != "" {
		t.Fatalf("a new event has cover (%q, %q), want none", bucket, key)
	}

	swapped, err := f.events.SwapCover(ctx, f.event.ID, "", "cover-bucket", slotA)
	if err != nil || !swapped {
		t.Fatalf("SwapCover from no cover = (%v, %v), want (true, nil)", swapped, err)
	}
	found, err := f.events.FindByID(ctx, f.event.ID, nil)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if found.CoverBucket != "cover-bucket" || found.CoverKey != slotA {
		t.Errorf("read back cover (%q, %q)", found.CoverBucket, found.CoverKey)
	}

	// A completion that read the event before the swap above expects no cover.
	swapped, err = f.events.SwapCover(ctx, f.event.ID, "", "other-bucket", slotB)
	if err != nil || swapped {
		t.Fatalf("SwapCover from a stale key = (%v, %v), want (false, nil)", swapped, err)
	}
	if bucket, key := f.storedCover(t); bucket != "cover-bucket" || key != slotA {
		t.Errorf("a stale swap left (%q, %q), want the cover unchanged", bucket, key)
	}

	swapped, err = f.events.SwapCover(ctx, f.event.ID, slotA, "new-bucket", slotB)
	if err != nil || !swapped {
		t.Fatalf("SwapCover from the live key = (%v, %v), want (true, nil)", swapped, err)
	}
	if bucket, key := f.storedCover(t); bucket != "new-bucket" || key != slotB {
		t.Errorf("after the swap the row holds (%q, %q)", bucket, key)
	}
}

func TestSwapCoverOfAMissingEventChangesNothing(t *testing.T) {
	f := newFixture(t)

	swapped, err := f.events.SwapCover(context.Background(), uuid.New(), "", "cover-bucket", "events/x/cover-a.jpg")
	if err != nil || swapped {
		t.Fatalf("SwapCover = (%v, %v), want (false, nil)", swapped, err)
	}
}

// The guard is what decides a race, so it is raced against the real database.
func TestSwapCoverLetsExactlyOneOfManyRacersWin(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	slotA := objectkey.CoverA(f.event.ID)

	const racers = 8
	results := make([]bool, racers)
	failures := make([]error, racers)

	var wg sync.WaitGroup
	for i := range racers {
		wg.Go(func() {
			results[i], failures[i] = f.events.SwapCover(ctx, f.event.ID, "", "cover-bucket", slotA)
		})
	}
	wg.Wait()

	wins := 0
	for i := range racers {
		if failures[i] != nil {
			t.Fatalf("racer %d: %v", i, failures[i])
		}
		if results[i] {
			wins++
		}
	}
	if wins != 1 {
		t.Errorf("%d racers swapped the cover, want exactly 1", wins)
	}
	if bucket, key := f.storedCover(t); bucket != "cover-bucket" || key != slotA {
		t.Errorf("the row holds (%q, %q)", bucket, key)
	}
}
