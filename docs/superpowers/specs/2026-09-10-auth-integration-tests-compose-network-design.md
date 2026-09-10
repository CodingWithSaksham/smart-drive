# Auth-service integration tests on the compose network

**Date:** 2026-09-10
**Branch:** `feat/auth-integration-tests-compose-network`
**Status:** Design approved; pending spec review
**Service:** `services/auth-service`

## Context

`tests/integration/auth_flow_test.go` currently boots its own Postgres and Redis
containers with testcontainers, inside two goroutines that nothing synchronizes.
The file at `HEAD` carries three defects:

1. **Shadowed `db`.** `newTestEnv` declares `var db *gorm.DB`, but the Postgres
   goroutine assigns with `db, err := database.NewPostgresDB(pgDSN)`. Because
   `:=` inside the closure declares a *new* `db`, the outer variable is never
   written and stays `nil`. `newTestEnv` then returns `&testEnv{db: db}`, so
   `env.db` is `nil` — yet roughly ten tests dereference it
   (`auth_flow_test.go:375, 428, 663, 725, 794, …`).
2. **Unsynchronized goroutines.** No `WaitGroup` or channel orders the two setup
   goroutines before the test goroutine reads `db` and `redisClient`. There is no
   happens-before edge, so this is a data race under `-race`.
3. **`SA2002`** (`go vet`). `t.Fatalf` is called from non-test goroutines at lines
   116, 122, 127, 132, 145, 151 and 156. `testing` requires `Fatal` to run on the
   test's own goroutine; from another goroutine it calls `runtime.Goexit` on that
   goroutine only and does not stop the test.

A fourth, separate failure surfaced only once the above were fixed and the suite
could actually execute: `TestLogout`'s `double logout — 500 (already revoked)`
subtest expects HTTP 500 (`auth_flow_test.go:859`) where the handler returns 200.

These defects hid behind a compile error: the package did not build against the
new `interfaces.UserCache` parameter of `NewAuthHandler`, so no integration test
had run in some time. A suite that silently skips — via `testing.Short()` and
`requireDocker` — is what allowed the breakage to sit unnoticed.

Separately, `NewAuthHandler(authSvc, redisClient, 60)` passes `60` as a
`time.Duration`, i.e. 60 nanoseconds. Redis logs a truncation warning on every
call:

```
specified duration is 60ns, but minimal supported value is 1ms - truncating to 1ms
```

## Goals

- Integration tests run against the compose-managed `postgres` and `redis` over
  Docker's internal network, resolving them by service DNS.
- No published host ports and no testcontainers.
- The test service is declared in the service's existing `docker-compose.yml`
  under a `test` profile — no separate override file, so the file remains the
  single definition used both for testing and for chaining all microservices.
- Test setup exercises the same constructors production uses, so the tests cover
  real wiring rather than a parallel test-only implementation.
- Setup failures fail loudly. Missing configuration aborts the run instead of
  skipping it.

## Non-goals

- Changing the shared `postgres`/`redis` service definitions in any per-service
  `docker-compose.yml`. Their byte-identical invariant must hold.
- Publishing host ports for Postgres or Redis.
- **The `Makefile` — explicitly out of scope.** The user is handling it in a
  separate task, so no Makefile target is added or changed here.
- Refactoring unrelated auth-service code.

**Consequence of leaving the Makefile alone.** The current
`make test-go SERVICE=auth-service` runs `go test ./...` with no `-short`, so it
will now execute the integration package on the host, where `DATABASE_URL` is
unset. Because the new setup fails loudly instead of skipping, that target will
fail for auth-service until the Makefile is updated. This is intended — it is the
same silent-skip behaviour that hid the original breakage — but it is a real
behaviour change for anyone running that target. Until then, run the suite with
the compose command below.

**Known pre-existing breakage, left alone.** A bare `make test-go` (no `SERVICE`)
is already broken for reasons unrelated to this work:

| Target | Problem |
|---|---|
| `services/event-service` | Compose file only — no Go code, and not listed in `go.work`, so `go test ./...` fails with "directory prefix . does not contain modules listed in go.work" |
| `services/anti-virus-service` | Build errors in untracked work-in-progress code: `internal/service/interfaces.go:32-34` references undefined `Batch`/`BatchFile`; `cmd/api/main.go:15` declares `cfg` and never uses it |
| `tools` | Directory does not exist in the repo |

## Architecture

```
                    docker network: smartdrive
  ┌───────────────────────────────────────────────────────────┐
  │                                                           │
  │   ┌──────────────┐        ┌──────────────┐                │
  │   │  postgres    │        │    redis     │                │
  │   │  :5432       │        │    :6379     │                │
  │   │  smartdrive  │        │              │                │
  │   │  smartdrive_ │        │              │                │
  │   │  test        │        │              │                │
  │   └──────┬───────┘        └──────┬───────┘                │
  │          │  DNS: postgres        │  DNS: redis            │
  │          └───────────┬───────────┘                        │
  │                      │                                    │
  │            ┌─────────┴──────────┐                         │
  │            │     auth-test      │  (profile: test)        │
  │            │  golang:1.25-alpine│                         │
  │            │  target: builder   │                         │
  │            │  go test ./tests/  │                         │
  │            │     integration    │                         │
  │            └────────────────────┘                         │
  └───────────────────────────────────────────────────────────┘
```

The test process runs *inside* the network, so `postgres` and `redis` resolve by
service name. Nothing is published to the host. The `auth-test` service is a new,
auth-specific service in auth-service's own compose file, gated behind a profile
so it stays out of `make up`. The shared `postgres`/`redis` blocks are untouched,
so the byte-identical invariant holds trivially and the file still merges cleanly
when chaining all microservices.

## Components

### 1. `services/auth-service/docker-compose.yml` (modified)

A new service, appended alongside the existing ones. Only the `postgres` and
`redis` blocks are load-bearing for the invariant; a new auth-specific service
does not affect it.

```yaml
  auth-test:
    build:
      context: .
      target: builder
    profiles: [test]
    networks: [smartdrive]
    depends_on:
      postgres: { condition: service_healthy }
      redis: { condition: service_healthy }
    environment:
      DATABASE_URL: postgres://smartdrive:${POSTGRES_PASSWORD:-smartdrive}@postgres:5432/smartdrive_test?sslmode=disable
      REDIS_URL: redis://redis:6379
    command: go test ./tests/integration -race -count=1
```

`target: builder` reuses the `golang:1.25-alpine` stage, which already has the
source at `/app` and dependencies downloaded. The `profiles: [test]` gate keeps
this service out of a plain `make up`.

Run it with:

```bash
docker compose -p smartdrive \
    -f services/auth-service/docker-compose.yml \
    --profile test run --rm auth-test
```

`docker compose run` starts `depends_on` services unless `--no-deps` is passed,
so Postgres and Redis come up healthy first.

The `-race` flag depends on cgo, which needs `gcc`. `golang:1.25-alpine` normally
ships it; if it does not, the fallback is to add `apk add --no-cache build-base`
to the builder stage or drop `-race`. This must be confirmed empirically before
it is wired in.

### 2. Test database creation (runtime, in Go)

`smartdrive_test` is created by the test setup rather than by a Postgres init
script. This keeps the shared `postgres` block byte-identical across services,
and it sidesteps the fact that entrypoint scripts run only on the first
initialisation of an empty data volume — the existing `pg-data` volume needs no
`make clean`.

The setup derives an admin URL from `DATABASE_URL` by rewriting its path to the
`postgres` maintenance database:

```go
func adminURLFrom(databaseURL string) (string, error) {
    u, err := url.Parse(databaseURL)
    if err != nil {
        return "", fmt.Errorf("parse DATABASE_URL: %w", err)
    }
    u.Path = "/postgres"
    return u.String(), nil
}
```

It then opens a connection that does **not** auto-migrate, so the `smartdrive`
dev database is never given auth tables:

```go
func ensureTestDB(adminURL string) error {
    db, err := gorm.Open(postgres.Open(adminURL), &gorm.Config{
        Logger: logger.Default.LogMode(logger.Silent),
    })
    if err != nil {
        return fmt.Errorf("connect to admin database: %w", err)
    }
    var exists bool
    if err := db.Raw(
        "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = ?)", testDBName,
    ).Scan(&exists).Error; err != nil {
        return fmt.Errorf("check for test database: %w", err)
    }
    if exists {
        return nil
    }
    if err := db.Exec("CREATE DATABASE " + testDBName).Error; err != nil {
        return fmt.Errorf("create test database: %w", err)
    }
    return nil
}
```

This relies on the connecting role having `CREATEDB`, which holds because
`POSTGRES_USER` is the cluster superuser. The rewrite target is the `postgres`
maintenance database rather than `smartdrive`, so it does not depend on the value
of `POSTGRES_DB`.

### 3. `tests/integration/auth_flow_test.go` (refactor)

`startPostgres` and `startRedis` stop booting containers and instead connect to
the compose services through the **production constructors**:

```go
func startPostgres(ctx context.Context, t *testing.T) (*gorm.DB, error) {
    url := os.Getenv("DATABASE_URL")
    if url == "" {
        return nil, errors.New("DATABASE_URL is not set — run via the auth-test compose service")
    }
    return database.NewPostgresDB(url)   // AutoMigrate happens inside
}

func startRedis(ctx context.Context, t *testing.T) (*redis.Client, error) {
    url := os.Getenv("REDIS_URL")
    if url == "" {
        return nil, errors.New("REDIS_URL is not set — run via the auth-test compose service")
    }
    return database.NewRedisClient(url)
}
```

`database.NewPostgresDB` already performs `AutoMigrate(&models.User{},
&models.RefreshToken{})`, so the explicit `AutoMigrate` call in the current
`startPostgres` is redundant and is removed. `database.NewRedisClient` already
parses the URL and pings, so the hand-rolled client construction goes away.

The two goroutines and the `sync.WaitGroup` are **deleted**. They existed only to
parallelize container boot, which no longer happens; connecting to running
services is fast and sequential. Setup collapses to straight-line code with
`t.Fatalf` on the test goroutine — which removes `SA2002` by construction rather
than patching around it.

Per-test isolation is restored explicitly, since tests now share a long-lived
database instead of getting a pristine container each:

```go
if err := db.Exec("TRUNCATE users, refresh_tokens RESTART IDENTITY CASCADE").Error; err != nil {
    t.Fatalf("truncate: %v", err)
}
```

`requireDocker` and the `testing.Short()` skip are removed. Tests fail loudly
when their dependencies are unreachable. The `testcontainers-go`, `moby/client`
and related dependencies come out of `go.mod` via `go mod tidy`, and the imports
of `tcpostgres`, `tcredis`, `testcontainers`, `wait` and `moby/client` are
dropped.

### 4. Behaviour fixes

#### Double logout → 401

The subtest asserts 500; the handler actually returned 200. Investigating why
changed the scope of this fix — it needs all four layers, not just the handler.

Root cause: `TokenRepository.Revoke` matches on hash alone.

```go
result := r.db.Model(&models.RefreshToken{}).
    Where("token_hash = ?", tokenHash).   // no "revoked = false"
    Update("revoked", true)
```

A second logout re-updates the already-revoked row, so `RowsAffected == 1` and
`Revoke` returns `nil` — no error reaches the handler, which answers 200. Note
this also contradicts `Revoke`'s own doc comment ("`ErrTokenNotFound` when no
rows are updated") and diverges from `FindByTokenHash`, which already filters
`revoked = ?`, false.

The fix, in dependency order:

1. **`internal/repository/token_repository.go`** — add `AND revoked = ?` (false)
   to `Revoke`'s `WHERE`, so revoking an already-revoked token affects zero rows
   and returns `ErrTokenNotFound` as documented. Blast radius is small: `Revoke`
   has exactly two callers, both in `auth_service.go`, and the one at line 398
   (`RefreshToken`, token rotation) discards the error, so its behaviour is
   unchanged.
2. **`internal/service/auth_service.go`** — `Logout` currently wraps the repo
   error as `failed to revoke token: %w`, which flattens the distinction. It
   returns an exported sentinel, `ErrRefreshTokenAlreadyRevoked`, when the repo
   reports `ErrTokenNotFound`.
3. **`internal/handlers/auth_handler.go`** — `Logout` maps
   `errors.Is(err, service.ErrRefreshTokenAlreadyRevoked)` to
   `utils.UnauthorizedError` (401); every other error keeps the existing 500.
   `handlers` already imports `internal/service` (`jwks_handler.go`,
   `oauth_handler.go`), so layering holds — the handler never imports
   `repository`.
4. **`tests/integration/auth_flow_test.go`** — the subtest is renamed to
   `double logout — 401 (already revoked)` and asserts 401.

`TestLogoutHandler` in `tests/unit/handler_test.go` covers only the success path
today, so this path is currently untested. New unit tests are added: the sentinel
yields 401, and a generic error still yields 500.

#### Cache TTL

`NewAuthHandler(authSvc, handlers.NewRedisUserCache(redisClient), 60)` becomes
`15*time.Minute`, matching the test's `AccessTokenExpiry` and the handler's
documented "should match access-token lifetime".

## Verification

1. `go build ./...` and `go vet ./...` in `services/auth-service` — vet must be
   clean, which is the `SA2002` regression check.
2. `go test -short ./...` — unit tests pass on the host.
3. The compose command above — all ten integration tests execute (none skip) and
   pass against compose Postgres and Redis.
4. `smartdrive_test` is created on a cluster that does not yet have it, and a
   second run succeeds without error (idempotent).
5. The `smartdrive` dev database is left without auth tables, proving the admin
   connection does not auto-migrate.
6. Confirm no testcontainers containers are created during a run
   (`docker ps` before/after) and that nothing new is published to the host.
7. `git diff` on `postgres`/`redis` blocks in the compose files must be empty,
   proving the byte-identical invariant still holds.

## Risks

| Risk | Mitigation |
|---|---|
| `-race` may not link in `golang:1.25-alpine` (needs gcc) | Verify empirically first; fall back to `apk add build-base` or drop `-race` |
| First run must pull `golang:1.25-alpine` | One-time cost |
| `CREATE DATABASE` needs `CREATEDB` on the connecting role | Holds because `POSTGRES_USER` is the cluster superuser; failure is loud and explicit |
| Shared database is polluted by a crashed run | `TRUNCATE … RESTART IDENTITY CASCADE` on every setup; the test DB is separate from the `smartdrive` dev DB |
| Current `make test-go SERVICE=auth-service` will start failing | Intended fail-loud behaviour; Makefile update is a separate task |

## Outcome once implemented

Integration tests exercise the same constructors, connection strings and network
paths as production, against the same Postgres and Redis versions the dev stack
uses. The setup has no unsynchronized goroutines and no forbidden `t.Fatalf`
calls, and a broken dependency now fails the run instead of skipping it.
