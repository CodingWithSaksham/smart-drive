package database

import (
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
func NewPostgresDB(databaseURL string) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(databaseURL), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		// Without this, a unique-constraint violation arrives as an opaque
		// driver error and the handler cannot tell a duplicate from a failure.
		TranslateError: true,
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
	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}
	if err := db.AutoMigrate(
		&models.Event{},
		&models.Photo{},
		&models.PhotoFace{},
		&models.ProcessedResult{},
	); err != nil {
		return nil, fmt.Errorf("failed to migrate tables: %w", err)
	}
	return db, nil
}
