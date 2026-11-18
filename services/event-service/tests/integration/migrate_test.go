package integration_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/migrations"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Each test here migrates a schema of its own, created empty and dropped after,
// rather than resetting `public`.
//
// The compose test profile points DATABASE_URL at the same `smartdrive`
// database the dev stack runs on, auth-service's tables included, so dropping
// `public` would wipe a developer's data to prove a migration works. A fresh
// schema on the search_path is an empty database as far as goose and GORM can
// tell — both resolve unqualified names through current_schema() — and it takes
// its goose version table with it when it is dropped. The other tests in this package
// keep the `public` schema TestMain migrated, untouched.
func emptySchema(t *testing.T) *sql.DB {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set — these run under the compose test profile")
	}

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open the database: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	schema := "migrate_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatalf("create schema %s: %v", schema, err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}
	})

	scoped, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse DATABASE_URL: %v", err)
	}
	query := scoped.Query()
	query.Set("search_path", schema)
	scoped.RawQuery = query.Encode()

	db, err := sql.Open("pgx", scoped.String())
	if err != nil {
		t.Fatalf("open schema %s: %v", schema, err)
	}
	// Registered after the drop, so it runs before it: a connection still open
	// in the schema would not stop the drop, but it should not outlive it.
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func migrateCtx(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func automigrate(db *gorm.DB) error {
	return db.AutoMigrate(&models.Event{}, &models.Photo{}, &models.PhotoFace{}, &models.ProcessedResult{}, &models.CoverObject{})
}

func TestMigrateBuildsTheSchemaFromScratch(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() error = %v, want nil", err)
	}

	for _, table := range []string{"events", "photos", "photo_faces", "processed_results", "cover_objects"} {
		var exists bool
		err := db.QueryRowContext(ctx,
			"SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname = current_schema() AND tablename = $1)",
			table).Scan(&exists)
		if err != nil {
			t.Fatalf("look up table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("Migrate() did not create %s", table)
		}
	}

	// The latest version is read from the files rather than written down here,
	// so the next migration does not have to edit this test to stay honest.
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithTableName(database.MigrationsTable))
	if err != nil {
		t.Fatalf("list the migrations: %v", err)
	}
	sources := provider.ListSources()
	if len(sources) == 0 {
		t.Fatal("migrations.FS holds no migrations")
	}
	want := sources[len(sources)-1].Version

	var got int64
	if err := db.QueryRowContext(ctx, "SELECT max(version_id) FROM "+database.MigrationsTable+" WHERE is_applied").Scan(&got); err != nil {
		t.Fatalf("read %s: %v", database.MigrationsTable, err)
	}
	if got != want {
		t.Errorf("%s is at %d, want the latest migration %d", database.MigrationsTable, got, want)
	}
}

func TestMigrateIsANoOpOnASecondRun(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("first Migrate() error = %v, want nil", err)
	}
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("second Migrate() error = %v, want nil: every boot after the first runs this", err)
	}
}

// TestMigrateAdoptsADatabaseAutoMigrateBuilt is how every database that exists
// today upgrades: its tables were built by AutoMigrate and it has no
// goose version table, so the baseline runs over tables that are already there.
func TestMigrateAdoptsADatabaseAutoMigrateBuilt(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open gorm: %v", err)
	}
	if err := automigrate(gdb.WithContext(ctx)); err != nil {
		t.Fatalf("AutoMigrate() error = %v", err)
	}

	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() over an AutoMigrate schema error = %v, want nil", err)
	}
}

// statementRecorder is a GORM logger that keeps every statement it is shown.
type statementRecorder struct {
	mu         sync.Mutex
	statements []string
}

func (r *statementRecorder) LogMode(logger.LogLevel) logger.Interface { return r }
func (r *statementRecorder) Info(context.Context, string, ...any)     {}
func (r *statementRecorder) Warn(context.Context, string, ...any)     {}
func (r *statementRecorder) Error(context.Context, string, ...any)    {}

func (r *statementRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	statement, _ := fc()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, statement)
}

// TestTheModelsMatchTheMigrations is the drift guard between the GORM tags and
// the SQL files. The models still describe the schema — the repositories query
// through them — so a tag the migrations do not carry is a column, index or
// constraint the code assumes and no database has. AutoMigrate over a migrated
// schema is the cheapest way to ask GORM what it thinks is missing: anything it
// would CREATE or ALTER is a difference.
func TestTheModelsMatchTheMigrations(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() error = %v, want nil", err)
	}

	recorder := &statementRecorder{}
	gdb, err := gorm.Open(postgres.New(postgres.Config{Conn: db}), &gorm.Config{Logger: recorder})
	if err != nil {
		t.Fatalf("open gorm: %v", err)
	}
	if err := automigrate(gdb.WithContext(ctx)); err != nil {
		t.Fatalf("AutoMigrate() error = %v", err)
	}

	for _, statement := range recorder.statements {
		verb := strings.ToUpper(strings.TrimSpace(statement))
		if strings.HasPrefix(verb, "CREATE") || strings.HasPrefix(verb, "ALTER") {
			t.Errorf("the models and the migrations disagree: AutoMigrate wanted to run %s", statement)
		}
	}
}

func TestConcurrentMigrateCallsDoNotRace(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() { errs[i] = database.Migrate(ctx, db) })
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("Migrate() call %d error = %v, want nil: the session lock should have made it wait its turn", i, err)
		}
	}
}

// TestThePhotoHashIndexIsPartialAndPerEvent covers what the drift guard cannot:
// it compares indexes by name, so a wrong column list or a lost WHERE would
// pass it. The dedupe contract is exactly this definition.
func TestThePhotoHashIndexIsPartialAndPerEvent(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	if err := database.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() error = %v, want nil", err)
	}

	var def string
	err := db.QueryRowContext(ctx,
		"SELECT indexdef FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_photos_event_sha256'").Scan(&def)
	if err != nil {
		t.Fatalf("read the index definition: %v", err)
	}

	// Postgres normalises the predicate (casts, parentheses), so match the parts.
	normal := strings.Join(strings.Fields(def), " ")
	for _, part := range []string{"CREATE UNIQUE INDEX", "(event_id, content_sha256)", "content_sha256)::text <> ''::text", "(status)::text <> 'failed'::text"} {
		if !strings.Contains(normal, part) {
			t.Errorf("index definition %q is missing %q", normal, part)
		}
	}
}

// TestMigrate00002UpgradesADatabaseHoldingPhotos is the upgrade every deployed
// database takes: photos already exist, none has a hash, and the new column and
// unique index have to land over them.
func TestMigrate00002UpgradesADatabaseHoldingPhotos(t *testing.T) {
	db := emptySchema(t)
	ctx := migrateCtx(t)

	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS, goose.WithTableName(database.MigrationsTable))
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	if _, err := provider.UpTo(ctx, 1); err != nil {
		t.Fatalf("UpTo(1) error = %v, want nil", err)
	}

	eventID := uuid.NewString()
	if _, err := db.ExecContext(ctx,
		"INSERT INTO events (id, owner_id, name) VALUES ($1, $2, 'upgrade')", eventID, uuid.NewString()); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	for range 2 {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO photos (id, event_id, bucket, object_key) VALUES ($1, $2, 'b', $3)",
			uuid.NewString(), eventID, uuid.NewString()); err != nil {
			t.Fatalf("insert pre-upgrade photo: %v", err)
		}
	}

	if _, err := provider.Up(ctx); err != nil {
		t.Fatalf("Up() over existing photos error = %v, want nil", err)
	}

	var rows, blank, noBatch int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*), count(*) FILTER (WHERE content_sha256 = ''), count(*) FILTER (WHERE batch_id IS NULL) FROM photos").
		Scan(&rows, &blank, &noBatch); err != nil {
		t.Fatalf("read photos: %v", err)
	}
	if rows != 2 || blank != 2 || noBatch != 2 {
		t.Fatalf("photos = %d, with empty hash = %d, without batch = %d; want 2, 2, 2", rows, blank, noBatch)
	}

	insertHashed := func() error {
		_, err := db.ExecContext(ctx,
			"INSERT INTO photos (id, event_id, bucket, object_key, content_sha256) VALUES ($1, $2, 'b', $3, 'hash')",
			uuid.NewString(), eventID, uuid.NewString())
		return err
	}
	if err := insertHashed(); err != nil {
		t.Fatalf("insert a hashed photo: %v", err)
	}
	if err := insertHashed(); err == nil {
		t.Fatal("a second live photo with the same (event, hash) was accepted, want the unique index to refuse it")
	}
}
