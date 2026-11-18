package integration_test

import (
	"context"
	"errors"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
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

// storedCover reads the columns directly: the point of the clearing test is what
// the row holds, not what a model says it holds.
func (f *fixture) storedCover(t *testing.T) (bucket, key string) {
	t.Helper()

	row := f.db.Raw("SELECT cover_bucket, cover_key FROM events WHERE id = ?", f.event.ID).Row()
	if err := row.Scan(&bucket, &key); err != nil {
		t.Fatalf("read the cover columns: %v", err)
	}
	return bucket, key
}

func TestUpdateCoverSetsThenReallyClearsTheColumns(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	if bucket, key := f.storedCover(t); bucket != "" || key != "" {
		t.Fatalf("a new event has cover (%q, %q), want none", bucket, key)
	}

	if err := f.events.UpdateCover(ctx, f.event.ID, "cover-bucket", "events/x/cover.jpg"); err != nil {
		t.Fatalf("UpdateCover: %v", err)
	}
	found, err := f.events.FindByID(ctx, f.event.ID, nil)
	if err != nil {
		t.Fatalf("FindByID: %v", err)
	}
	if found.CoverBucket != "cover-bucket" || found.CoverKey != "events/x/cover.jpg" {
		t.Errorf("read back cover (%q, %q)", found.CoverBucket, found.CoverKey)
	}

	// Empty strings are zero values, which a struct update would silently skip.
	if err := f.events.UpdateCover(ctx, f.event.ID, "", ""); err != nil {
		t.Fatalf("clear the cover: %v", err)
	}
	if bucket, key := f.storedCover(t); bucket != "" || key != "" {
		t.Errorf("after clearing the row holds (%q, %q), want both empty", bucket, key)
	}
}

func TestUpdateCoverOfAMissingEventIsANotFound(t *testing.T) {
	f := newFixture(t)

	err := f.events.UpdateCover(context.Background(), uuid.New(), "cover-bucket", "events/x/cover.jpg")
	if !errors.Is(err, interfaces.ErrEventNotFound) {
		t.Fatalf("UpdateCover = %v, want ErrEventNotFound", err)
	}
}
