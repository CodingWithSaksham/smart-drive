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

Python in the model service always runs through `uv` (`uv run ...`, deps in `services/model/pyproject.toml` + `uv.lock`; there is a `.venv` at `services/model/.venv`). Go builds through the workspace (`go.work`).

Compose extras: `docker compose --profile tools up -d` adds kafdrop (:9000) and pgadmin (:5050). Each service owns a self-contained `docker-compose.yml` with its deps inline — the Makefile chains them one at a time under the shared project name `smartdrive`; a single merged `-f` run breaks build contexts.

Pre-commit runs ruff (lint+fix+format), commitizen, pytest unit-only (`-n 2`), and `docker compose config` lint.

## Architecture

Polyglot monorepo: **Go 1.25 microservices** (workspace at `go.work`: auth-service, payment-service, anti-virus-service) + **Python CV/ML service** (`services/model`, requires-python ≥3.11). `services/event-service` owns events, their photos and the face matches found in them; it talks to the CV service over two SQS queues defined in `services/face-recognition/docs/contracts.md`, and its own `README.md` covers the routes and the upload flow.

### Request flow

Clients → **Caddy** (`caddy/Caddyfile`, host `api.smartdrive.app`, `tls internal`) → services by path prefix:

- `/api/auth/*` → auth-service:8081 · `/api/payments/*` → payment-service:8082 · `/api/av/*` → anti-virus-service:8083 · `/api/events/*` → event-service:8084 · `/api/model/*` → model-gateway:8000
- gRPC on `:50052` → query-service (h2c passthrough) for external clients (mobile)

### CV pipeline (services/model)

From the model README: Go backend / REST clients hit the **gateway** (FastAPI REST↔Kafka bridge), which publishes to Kafka topics `sd.face.register`, `sd.image.index` (dlq: `sd.image.index.dlq`, 8 partitions/topic). Two consumers:

- **embedding** (`embedding/server.py`, gRPC :50051) — face registration: ProcessPoolExecutor + face_recognition/dlib, embeddings written to Redis
- **indexer** (`indexer/consumer.py`, ×N workers) — downloads event images (aiohttp, 32 concurrent), extracts faces + EXIF, adds to per-event **FAISS** index, persists FAISS blobs + image meta + event status to Redis, publishes `sd.image.indexed`

**query** (`query/server.py`, gRPC :50052) — `filter_by_person` (FAISS ANN), `filter_by_timestamp` (EXIF scan), `filter_combined`, `event_index_status`; in-memory FAISS LRU cache (64 events), embeddings read from Redis.

Redis doubles as the pipeline's storage (embeddings, FAISS blobs, image metadata, event status) and as the auth-service token store. `cvservice/cv_client.go` is a Go client for the query gRPC service.

### Go services

- Fiber v3 + GORM. **No migration files** — `AutoMigrate` in `internal/database/postgres.go` IS the schema history (use the `create-migration` skill for schema changes). Layering: `handlers → service → repository → models`, interfaces in `internal/interfaces`.
- auth-service: OTP email registration, JWT (access + rotating refresh tokens in Redis), Google OAuth2, JWKS endpoint (`/.well-known/jwks.json`).
- Tests: `tests/unit` (testify mocks of interfaces, httptest + fiber) vs `tests/integration` (testcontainers postgres/redis). Use the `gen-test` skill.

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
