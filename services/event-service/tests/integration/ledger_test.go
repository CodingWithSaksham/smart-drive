package integration_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/repository"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// These run against a real Postgres, because what they check is a SQL guard.
//
// The unit tests beside the service drive a hand-written double of the ledger,
// and that double can only ever prove it agrees with itself: it restates the
// rule in Go, so a guard that is wrong in SQL passes the whole suite. That is
// not hypothetical — the rule this file exists for was wrong in SQL for two
// commits while every test stayed green, because the double had the same
// mistake.
//
// They skip when DATABASE_URL is unset, which is how the compose test profile
// runs them and how a developer's machine does not.

func testDB(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set — these run under the compose test profile")
	}

	db, err := database.NewPostgresDB(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open the test database: %v", err)
	}
	return db
}

// newPhoto inserts a real event and photo, and returns the photo's id.
//
// A ledger row carries a foreign key to a photo, so a random UUID is refused by
// the database before the guard under test is ever consulted — and the cascade
// that removes the ledger row with its photo is the cleanup.
func newPhoto(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()

	event := models.Event{
		ID:      uuid.New(),
		OwnerID: uuid.New(),
		Name:    "ledger-test-" + uuid.New().String(),
	}
	if err := db.Create(&event).Error; err != nil {
		t.Fatalf("create the event: %v", err)
	}

	photo := models.Photo{
		ID:        uuid.New(),
		EventID:   event.ID,
		Bucket:    "test-bucket",
		ObjectKey: "events/" + event.ID.String() + "/" + uuid.New().String() + ".jpg",
		Status:    models.PhotoStatusPending,
	}
	if err := db.Create(&photo).Error; err != nil {
		t.Fatalf("create the photo: %v", err)
	}

	t.Cleanup(func() {
		if err := db.Exec("DELETE FROM events WHERE id = ?", event.ID).Error; err != nil {
			t.Errorf("clean up event %s: %v", event.ID, err)
		}
	})
	return photo.ID
}

// ledger is one job key of this test's own, so a parallel run cannot see it.
func newLedger(t *testing.T, db *gorm.DB) (*repository.ProcessedResultRepository, string) {
	t.Helper()

	repo := repository.NewProcessedResultRepository(db)
	jobKey := "test:" + uuid.New().String()

	t.Cleanup(func() {
		if err := db.Exec("DELETE FROM processed_results WHERE job_key = ?", jobKey).Error; err != nil {
			t.Errorf("clean up %q: %v", jobKey, err)
		}
	})
	return repo, jobKey
}

func TestTheLedgerGuard(t *testing.T) {
	db := testDB(t)
	repo, jobKey := newLedger(t, db)
	photoID := newPhoto(t, db)
	ctx := context.Background()

	base := time.Now().UTC().Truncate(time.Second)
	older := base.Add(-time.Minute)
	newer := base.Add(time.Minute)

	// The first result claims the ledger.
	if applied, err := repo.Record(ctx, jobKey, photoID, base); err != nil || !applied {
		t.Fatalf("the first claim: applied=%v err=%v, want true, nil", applied, err)
	}

	// Note what is *not* asserted here: that an immediate duplicate is refused.
	// It is not — the claim has just been taken and not yet applied, so a
	// redelivery of the same result is exactly the retry the unapplied branch
	// exists to allow. Duplicates are refused once the claim is marked applied,
	// which is asserted below.

	t.Run("an older result is refused while the claim is unapplied", func(t *testing.T) {
		// The whole point of the guard. A newer result has claimed the row and is
		// still applying; an older one is redelivered. If the unapplied branch
		// admits it, the older result takes the claim and overwrites the newer
		// one's matches — the roll-back the ledger exists to prevent.
		if applied, err := repo.Record(ctx, jobKey, photoID, older); err != nil || applied {
			t.Errorf("an older result took an unapplied claim: applied=%v err=%v, want false, nil", applied, err)
		}
	})

	t.Run("the same result retries an unapplied claim", func(t *testing.T) {
		// The other half: a crashed apply must be retryable, or the photo stays
		// queued with nothing able to move it.
		if applied, err := repo.Record(ctx, jobKey, photoID, base); err != nil || !applied {
			t.Errorf("a retry of the claim was refused: applied=%v err=%v, want true, nil", applied, err)
		}
	})

	t.Run("a newer result lands as a reprocess", func(t *testing.T) {
		if applied, err := repo.Record(ctx, jobKey, photoID, newer); err != nil || !applied {
			t.Errorf("applied=%v err=%v, want true, nil", applied, err)
		}
	})

	if err := repo.MarkApplied(ctx, jobKey); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}

	t.Run("once applied, a duplicate is refused", func(t *testing.T) {
		if applied, err := repo.Record(ctx, jobKey, photoID, newer); err != nil || applied {
			t.Errorf("applied=%v err=%v, want false, nil", applied, err)
		}
	})

	t.Run("once applied, an older result is refused", func(t *testing.T) {
		if applied, err := repo.Record(ctx, jobKey, photoID, older); err != nil || applied {
			t.Errorf("applied=%v err=%v, want false, nil", applied, err)
		}
	})

	t.Run("a later reprocess still lands", func(t *testing.T) {
		latest := newer.Add(time.Minute)
		if applied, err := repo.Record(ctx, jobKey, photoID, latest); err != nil || !applied {
			t.Errorf("applied=%v err=%v, want true, nil", applied, err)
		}
		// And it clears the applied marker, so the claim it just took is
		// retryable if this attempt does not finish.
		if applied, err := repo.Record(ctx, jobKey, photoID, latest); err != nil || !applied {
			t.Errorf("the fresh claim was not retryable: applied=%v err=%v, want true, nil", applied, err)
		}
	})
}

// TestTheEventsTableHasNoComputedColumn checks the tag that keeps AutoMigrate
// from creating a column nothing writes.
//
// The unit test beside the model asserts the flag; this asserts what the flag is
// for. A created column would stay NULL, and the counting query's `events.*`
// would return it alongside the subquery's alias — two columns named
// photo_count, with the reported number depending on scan order.
func TestTheEventsTableHasNoComputedColumn(t *testing.T) {
	db := testDB(t)

	var columns []string
	if err := db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'events'`).
		Scan(&columns).Error; err != nil {
		t.Fatalf("read the events columns: %v", err)
	}
	if len(columns) == 0 {
		t.Fatal("the events table has no columns, so this test proves nothing")
	}

	for _, name := range columns {
		if name == "photo_count" {
			t.Errorf("events has a photo_count column, so the counting query returns it alongside its own alias; columns: %v", columns)
		}
	}
}
