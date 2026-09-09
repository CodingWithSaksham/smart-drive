---
name: create-migration
description: Use when adding or changing GORM models, database fields, or tables in any SmartDrive Go service (auth-service, payment-service, anti-virus-service), or when a schema change is requested
---

# create-migration

Schema changes in SmartDrive Go services follow one pattern — **there are no migration files**. Tables are created and updated by GORM `AutoMigrate` in `services/<svc>/internal/database/postgres.go`.

## Steps

1. Add or edit the model in `services/<svc>/internal/models/` with GORM tags on every field:
   `gorm:"primaryKey"`, `gorm:"uniqueIndex"`, `gorm:"not null"`, `gorm:"size:255"`.
   Use `*time.Time` (not `time.Time`) so NULLs survive round-trips.
2. Register the model in the `AutoMigrate` call in `services/<svc>/internal/database/postgres.go` — the argument list IS the migration history. New model = add one line to the existing call.
3. If the service reads/writes the model, add a repository under `services/<svc>/internal/repository/` following the existing repository pattern.
4. Compile and test: `cd services/<svc> && go test ./...`

## What AutoMigrate will NOT do

- Drop columns or tables (removed struct fields stay in the DB)
- Change column types on existing columns
- Rename columns

Destructive changes need a handwritten `ALTER` — run it manually against the dev DB and tell the user it must also run in prod.

## Quick Reference

| Need | Where |
|------|-------|
| Model structs | `services/<svc>/internal/models/` |
| AutoMigrate registration | `services/<svc>/internal/database/postgres.go` |
| DB access layer | `services/<svc>/internal/repository/` |
| DB-backed tests | `services/<svc>/tests/integration/` (testcontainers) |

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
