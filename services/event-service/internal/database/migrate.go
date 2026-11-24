package database

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/event-service/migrations"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

// MigrationsTable is goose's history table. auth-service shares the
// `smartdrive` database, so the default `goose_db_version` would be one history
// for two services' migrations.
const MigrationsTable = "event_service_goose_db_version"

// Migrate applies every pending migration in migrations.FS.
//
// It runs under a Postgres session advisory lock because every replica calls it
// on boot: two pods starting together would otherwise both find version 0 and
// race on the same CREATE, and the loser would fail its startup.
func Migrate(ctx context.Context, db *sql.DB) error {
	locker, err := lock.NewPostgresSessionLocker()
	if err != nil {
		return fmt.Errorf("create migration lock: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS,
		goose.WithSessionLocker(locker), goose.WithTableName(MigrationsTable))
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	return nil
}
