package database

import (
	"fmt"
	"os"
	"sync"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var DB *gorm.DB

func init() {
	var wg sync.WaitGroup

	// Using a single Wait Group incase we add another DB like Redis for caching
	wg.Add(1)

	// Goroutine to load Postgres
	go func() {
		defer wg.Done()
		initPostgres()
	}()

	wg.Wait()

	migrateTables()
}

func initPostgres() {
	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s sslmode=%s",
		os.Getenv("DB_HOST"),
		os.Getenv("DB_USER"),
		os.Getenv("DB_PASSWORD"),
		os.Getenv("DB_NAME"),
		os.Getenv("DB_PORT"),
		os.Getenv("DB_SSLMODE"),
	)

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		panic("Failed to connect to postgres")
	}

	DB = db
}

func migrateTables() {
	DB.AutoMigrate(&User{})
}
