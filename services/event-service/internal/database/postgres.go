package database

import (
	"context"
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// NewPostgresDB follows auth-service/internal/database/postgres.go: it opens,
// pings, configures, and migrates the event-service database.
//
// The AutoMigrate argument list is the schema history. It cannot rename a
// column, change a column's type, or drop a table, so the rename from the
// string-keyed `uploads` table to the UUID-keyed `photos` table is not
// something this call performs — see the note in README.md.
//
// The context bounds the whole call. Every step here talks to a host this
// service is about to depend on, and none of them carries a deadline of its own:
// a host that accepts the connection and then stops answering would hold the
// caller before it ever listens, so /healthz answers nothing while an
// orchestrator restart-loops a pod that has nothing wrong with it.
func NewPostgresDB(ctx context.Context, databaseURL string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		// Without this, a unique-constraint violation arrives as an opaque
		// driver error and the handler cannot tell a duplicate from a failure.
		TranslateError: true,
		// GORM's own connect-time ping runs on context.Background(). It is turned
		// off so that the ping below, which carries the caller's deadline, is the
		// one that happens — otherwise the context would bound everything except
		// the step most likely to hang.
		DisableAutomaticPing: true,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to get underlying sql.DB: %w", err)
	}
	sqlDB.SetMaxOpenConns(25)
	sqlDB.SetMaxIdleConns(5)

	// Every failure past this point closes the pool before returning.
	//
	// gorm.Open has already dialled by now, and sql.DB is a pool with a
	// background connection opener that holds its own reference. Returning an
	// error without closing leaves the caller holding nothing it can use to
	// close: the handle goes out of scope with the pool still live, its
	// connections stay open until the process exits, and a caller that retries
	// the connection — a supervisor loop, an orchestrator restarting in place —
	// leaks another pool each time. The error path is the one that repeats, so
	// it is the one that must not leak.
	if err := sqlDB.PingContext(ctx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}
	if err := db.WithContext(ctx).AutoMigrate(
		&models.Event{},
		&models.Photo{},
		&models.PhotoFace{},
		&models.ProcessedResult{},
	); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("failed to migrate tables: %w", err)
	}
	return db, nil
}
