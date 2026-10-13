# CLAUDE.md

## Architecture

Polyglot monorepo: **Go 1.25 microservices** (workspace at `go.work`: auth-service, payment-service, anti-virus-service) + **Python services** (`services/model`, the CV gateway, and `services/face-recognition`, face registration and event-photo matching — both requires-python ≥3.11). `services/event-service` is a placeholder (compose file only — Caddy routes 502 until it ships).

### Request flow

Clients → **Caddy** (`caddy/Caddyfile`, host `api.smartdrive.app`, `tls internal`) → services by path prefix:

- `/api/auth/*` → auth-service:8081 · `/api/events/*` -> events-service · `/api/model/*` → model-gateway:8000 · `/api/faces/*` → face-recognition's API (`api:8000`, two processes from one image)

### Go services

- Fiber v3 + GORM. **No migration files** — `AutoMigrate` in `internal/database/postgres.go` IS the schema history (use the `create-migration` skill for schema changes). Layering: `handlers → service → repository → models`, interfaces in `internal/interfaces`.
- auth-service: JWT (access + rotating refresh tokens in Redis), Google OAuth2, JWKS endpoint (`/.well-known/jwks.json`).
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
