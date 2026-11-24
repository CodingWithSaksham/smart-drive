package integration_test

import (
	"context"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/migrations"

	"github.com/google/uuid"
	"github.com/pressly/goose/v3"
)

// TestMigrate00004LeavesExistingPhotosUnsigned is the upgrade a deployed database
// takes: a photo already there was never signed, so /complete must go on
// re-hashing it. The Down runs too, since nothing else ever executes it.
func TestMigrate00004LeavesExistingPhotosUnsigned(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithTableName(database.MigrationsTable))
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	if _, err := provider.UpTo(ctx, 3); err != nil {
		t.Fatalf("UpTo(3) error = %v, want nil", err)
	}

	eventID, photoID := uuid.NewString(), uuid.NewString()
	if _, err := db.ExecContext(ctx,
		"INSERT INTO events (id, owner_id, name) VALUES ($1, $2, 'before signing')", eventID, uuid.NewString()); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		"INSERT INTO photos (id, event_id, bucket, object_key) VALUES ($1, $2, 'b', 'k')", photoID, eventID); err != nil {
		t.Fatalf("insert photo: %v", err)
	}

	if _, err := provider.UpTo(ctx, 4); err != nil {
		t.Fatalf("UpTo(4) over an existing photo error = %v, want nil", err)
	}

	var signed bool
	if err := db.QueryRowContext(ctx, "SELECT checksum_signed FROM photos WHERE id = $1", photoID).Scan(&signed); err != nil {
		t.Fatalf("read checksum_signed: %v", err)
	}
	if signed {
		t.Error("a photo from before the migration reads as signed")
	}

	if _, err := db.ExecContext(ctx, "UPDATE photos SET checksum_signed = NULL WHERE id = $1", photoID); err == nil {
		t.Error("checksum_signed accepted NULL, want NOT NULL")
	}

	if _, err := provider.DownTo(ctx, 3); err != nil {
		t.Fatalf("DownTo(3) error = %v, want nil", err)
	}

	var columns int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM information_schema.columns
		 WHERE table_schema = current_schema() AND table_name = 'photos' AND column_name = 'checksum_signed'`).
		Scan(&columns); err != nil {
		t.Fatalf("read the columns: %v", err)
	}
	if columns != 0 {
		t.Error("checksum_signed survived the Down")
	}
}

// TestTheChecksumFlagSurvivesARoundTrip covers both values in one insert, since a
// false is a zero value GORM may leave to the column default, and both lookups the
// service decides from.
func TestTheChecksumFlagSurvivesARoundTrip(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	rows := make([]models.Photo, 0, 2)
	for _, signed := range []bool{true, false} {
		id := uuid.New()
		rows = append(rows, models.Photo{
			ID: id, EventID: f.event.ID, Bucket: "photo-bucket", ObjectKey: "events/" + id.String() + ".jpg",
			Status: models.PhotoStatusPending, ContentSHA256: id.String(), ChecksumSigned: signed,
		})
	}
	if err := f.photos.CreateBatch(ctx, rows); err != nil {
		t.Fatalf("CreateBatch: %v", err)
	}

	for _, row := range rows {
		found, err := f.photos.FindByID(ctx, row.ID)
		if err != nil {
			t.Fatalf("FindByID: %v", err)
		}
		if found.ChecksumSigned != row.ChecksumSigned {
			t.Errorf("FindByID read ChecksumSigned = %v, want %v", found.ChecksumSigned, row.ChecksumSigned)
		}

		hashed, err := f.photos.FindByHashes(ctx, f.event.ID, []string{row.ContentSHA256})
		if err != nil {
			t.Fatalf("FindByHashes: %v", err)
		}
		if len(hashed) != 1 || hashed[0].ChecksumSigned != row.ChecksumSigned {
			t.Errorf("FindByHashes read %+v, want one row with ChecksumSigned = %v", hashed, row.ChecksumSigned)
		}
	}
}
