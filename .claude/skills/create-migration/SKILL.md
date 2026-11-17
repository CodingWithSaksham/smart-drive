---
name: create-migration
description: Use when adding or changing GORM models, database fields, or tables in any SmartDrive Go service (auth-service, event-service, payment-service, anti-virus-service), or when a schema change is requested
---

# create-migration

Two patterns, by service:

- **event-service** — goose SQL files in `services/event-service/migrations/`. See the next section.
- **auth-service** (and any other Go service) — **no migration files**. Tables are created and updated by GORM `AutoMigrate` in `services/<svc>/internal/database/postgres.go`. See "AutoMigrate services" below.

## event-service (goose)

The files in `services/event-service/migrations/` are embedded (`migrations.FS`) and applied on boot by `database.Migrate` under a Postgres session advisory lock. Never call `AutoMigrate` there.

1. Add the next numbered file: `000NN_<snake_name>.sql` (e.g. `00002_photo_caption.sql`). Never edit a file that has shipped.
2. Give it both sections:
   ```sql
   -- +goose Up
   ALTER TABLE photos ADD COLUMN IF NOT EXISTS caption text;
   CREATE INDEX IF NOT EXISTS idx_photos_caption ON photos USING btree (caption);

   -- +goose Down
   DROP INDEX IF EXISTS idx_photos_caption;
   ALTER TABLE photos DROP COLUMN IF EXISTS caption;
   ```
3. Change the GORM tags in `internal/models/` to match, exactly — type, size, `not null`, default, index names. `TestTheModelsMatchTheMigrations` runs `AutoMigrate` over the migrated schema and fails on any `CREATE`/`ALTER` it would issue, so a mismatch shows up as the SQL GORM wanted to run.
4. Run it against a database: `cd services/event-service && DATABASE_URL=... go test ./tests/integration -run Migrat -p 1 -count=1`, then the full suite with `-p 1`.

Renames, type changes and drops are ordinary migrations here — write them in the Up section.

## AutoMigrate services

### Steps

1. Add or edit the model in `services/<svc>/internal/models/` with GORM tags on every field:
   `gorm:"primaryKey"`, `gorm:"uniqueIndex"`, `gorm:"not null"`, `gorm:"size:255"`.
   Use `*time.Time` (not `time.Time`) so NULLs survive round-trips.
2. Register the model in the `AutoMigrate` call in `services/<svc>/internal/database/postgres.go` — the argument list IS the migration history. New model = add one line to the existing call.
3. If the service reads/writes the model, add a repository under `services/<svc>/internal/repository/` following the existing repository pattern.
4. Compile and test: `cd services/<svc> && go test ./...`

### What AutoMigrate will NOT do

- Drop columns or tables (removed struct fields stay in the DB)
- Change column types on existing columns
- Rename columns

Destructive changes need a handwritten `ALTER` — run it manually against the dev DB and tell the user it must also run in prod.

## Quick Reference

| Need | Where |
|------|-------|
| Model structs | `services/<svc>/internal/models/` |
| AutoMigrate registration | `services/<svc>/internal/database/postgres.go` |
| event-service migrations | `services/event-service/migrations/000NN_<snake_name>.sql` |
| DB access layer | `services/<svc>/internal/repository/` |
| DB-backed tests | `services/<svc>/tests/integration/` (auth-service: testcontainers; event-service: `DATABASE_URL`) |

## Example — adding a table to auth-service

```go
// services/auth-service/internal/models/session.go
type Session struct {
    ID        uuid.UUID  `gorm:"type:uuid;primaryKey"`
    UserID    uuid.UUID  `gorm:"type:uuid;not null;index"`
    CreatedAt *time.Time
}
```

```go
// services/auth-service/internal/database/postgres.go — add to the existing call:
db.AutoMigrate(&models.User{}, &models.RefreshToken{}, &models.Session{})
```

## Common Mistakes

- Adding a model but forgetting the `AutoMigrate` line → table silently never exists.
- Using `time.Time` instead of `*time.Time` → GORM null scan errors.
- Dropping a struct field and expecting the column to disappear → AutoMigrate ignores it.
- Registering `AutoMigrate` in a new place instead of the existing call in `postgres.go`.
