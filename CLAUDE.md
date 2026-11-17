# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Commands

All from repo root unless noted. Root Makefile drives everything.

```bash
make up / down / logs        # dev infra — chains root + per-service docker-compose.yml files
make build [SERVICE=auth-service]   # build images
make test                    # all Go (race, count=1) + Python unit tests
make test-go [SERVICE=auth-service] # Go only, optionally one service
make test-python             # Python unit only (-m "not integration")
make test-python-all         # Python incl. integration (needs Redis/Kafka)
make lint / fmt / vet / tidy # go vet + ruff check; gofmt + ruff format; go mod tidy + work sync
make proto                   # buf generate api/proto (Go) + scripts/compile_proto.sh (Python)
make install-tools           # buf, goimports, pre-commit, ruff, pytest
```

Single tests:

```bash
cd services/auth-service && go test ./tests/unit -run TestLogin -race -count=1
cd services/model && uv run pytest tests/test_config.py::TestConfigDefaults::test_default_kafka_brokers
```

Python in the model service always runs through `uv` (`uv run ...`, deps in `services/model/pyproject.toml` + `uv.lock`; there is a `.venv` at `services/model/.venv`). Go builds per module (`cd services/<service> && go test ./...`; each service owns its `go.mod`, and there is no `go.work` — it is gitignored).

Compose extras: `docker compose --profile tools up -d` adds pgadmin (:5050). Each service owns a self-contained `docker-compose.yml` with its deps inline — the Makefile chains them one at a time under the shared project name `smartdrive`; a single merged `-f` run breaks build contexts.

Pre-commit runs ruff (lint+fix+format), commitizen, pytest unit-only (`-n 2`), and `docker compose config` lint.

## Architecture

Polyglot monorepo: **Go 1.26 microservices** (`services/auth-service`, `services/event-service` — each its own module) + **Python services** (`services/face-recognition`, face registration and event-photo matching — requires-python ≥3.11).

### Request flow

Clients → **Caddy** (`caddy/Caddyfile`, site address `{$SITE_ADDRESS:localhost}` — dev is https://localhost, a deploy is `<ip>.sslip.io` until a domain exists) → services by path prefix:

- `/api/auth/*` → auth-service:8081 · `/api/events/*` → event-service:8084 · `/api/faces/*` (incl. `/me` and `/register`) → face-recognition's API (`api:8000`, two processes from one image)
- Unknown `/api/*` → JSON 404 (there is no `/api/model/*`); every non-API path → `frontend:3000`

### Go services

- Fiber v3 + GORM. Schema changes use the `create-migration` skill. auth-service has **no migration files** — `AutoMigrate` in `internal/database/postgres.go` IS its schema history. event-service uses embedded goose SQL files in `migrations/` (`000NN_<snake_name>.sql`, applied on boot by `database.Migrate`); `TestTheModelsMatchTheMigrations` fails if its GORM tags drift from them. Layering: `handlers → service → repository → models`, interfaces in `internal/interfaces`.
- auth-service: JWT (access + rotating refresh tokens in Redis), Google OAuth2, JWKS endpoint (`/.well-known/jwks.json`).
- Tests, auth-service: `tests/unit` (testify mocks of interfaces, httptest + fiber) vs `tests/integration` (testcontainers postgres/redis). Use the `gen-test` skill.
- Tests, event-service — a deliberate departure, documented in its README: stdlib `testing` only, in the folder of the thing under test (`internal/**/*_test.go`), with hand-written fakes in `internal/testutil`. There is no mocking framework and `go.mod` carries neither testify nor testcontainers — do not add them. Integration lives in `tests/integration` and needs `DATABASE_URL` (the compose Postgres; production is RDS); `tests/smoke` runs the service as a service and skips tiers whose dependencies are absent. `-p 1` is mandatory whenever a database is up — three packages migrate the same one.

### Python conventions

- **Pydantic-first**: config is `pydantic-settings` `BaseSettings` (`shared/config.py`), route params/validation are pydantic models, request-body checks are `model_validator`s — not hand-rolled checks in "validator" modules.
- Shared singletons injected via `Depends` + `Annotated` providers in `gateway/deps.py` reading `app.state` — never module globals.
- Tests: `asyncio_mode = auto`, xdist `--dist=loadscope`, strict markers `unit`/`integration`, shared fixtures in `tests/conftest.py` (reuse them). Ruff config: line-length 100, ANN enforced outside tests.
- When asked whether a framework can do something, verify against the installed version — don't assert from memory (see `tasks/lessons.md`).

### Protobuf

`buf.gen.yaml` at root generates from `api/proto/{auth,face}` into Go stubs under `services/<svc>/internal/gen/` and Python stubs via `services/model/scripts/compile_proto.sh`.

### Git

- **Commits are allowed in this repo.** You may run `git commit` (and `git add` to stage it) once the work is verified — tests run, output checked. This deliberately overrides the global `~/.claude/CLAUDE.md` "NEVER commit or push" rule, for this project only.
- **Never add Claude/AI attribution.** No `Co-Authored-By:` trailer, no "Generated with Claude Code", no mention of Claude in the commit message, the PR body, or code comments. Commits must read as the user's own work.
- **Never push.** `git push` and `git merge` stay off-limits — skip them and say what would have been run.
- Match the existing commit style (conventional commits, `type(scope): summary` — commitizen runs in pre-commit).
