# Retroactive event-photo matching — implementation plan (v2, both services)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development. Steps use checkbox (`- [ ]`) syntax.

**Goal:** A user who registers *after* an event still sees that event's photographs, by producing the `photo_faces` rows a late registration was never able to produce.

**Spec:** `services/face-recognition/docs/retroactive-matching.md` (the design note — measurements, the indexed-scan shape, the open legal inputs) and `tasks/retroactive-matching-plan.md` (the handoff plan; superseded where the corrections table below says so).

## Context — why this was re-planned

v1 of this plan was approved with the events-service placed **out of scope**: `pr-23-events` was unmerged, so the plan documented the Events-side requirement in `contracts.md` and stopped. That rested on the consumer not existing.

Since then upstream `main` gained `6cd7306 feat: Implement event microservice`. The consumer is real, so the feature cannot work without it: a presence message published today reaches a strict decoder, is refused, and redrives to the DLQ. The work is now one change across two services.

**The plan's own reasoning is unchanged.** Only the scope is: Part A is exactly the previously-approved face-recognition work, and Part B is the Events side that v1 deferred.

## Preconditions

1. **The branch must be on the merged tree.** This worktree is at `9c566b2`; upstream `main` is at `6cd7306`. Syncing is the human partner's to do — the session is forbidden to fetch, merge or push. Every Go task below assumes `6cd7306` (or its merge) is in place.
2. **The face-recognition side is unchanged by that merge** — verified: `git diff 9c566b2 main -- services/face-recognition` is empty, and the two docs carried in are identical.
3. **LocalStack for the face-recognition integration tests.** Port 4566 is held by the root `smartdrive` stack's LocalStack, so the test stack's own cannot bind. Decide before Task 2's pipeline test: either stop the root stack's LocalStack, or point the face-recognition tests at it (they pin `localhost:4566`, which is the same address).

## Global Constraints

- **One queue each way.** No new queues, DLQs or redrive policies. Scan requests ride `SQS_JOB_QUEUE_URL`; presence messages ride `SQS_RESULTS_QUEUE_URL`.
- **Every message carries an explicit `message_type`** — `job`, `scan_request`, `result`, `presence`. Nothing is deployed, so `JobMessage`/`ResultMessage` and Go's `Job`/`Result` may break. Shape-sniffing is rejected: with one queue carrying two types, a malformed body must be reported as the type it *claimed*, not as whichever model failed last.
- **`contracts.md` is the authority for both services.** event-service's README says so explicitly ("this document does not restate that contract — read it there"), so it documents all four messages and its README's "two SQS messages" line is corrected.
- **Alembic for face-recognition** (`revision = "002"`, `down_revision = "001"`, hand-written — no `script.py.mako`); **`AutoMigrate` for event-service** (`internal/database/postgres.go` is the schema history).
- **The `LIMIT` grows; it is never a result cap.** **No range predicate on `embedding`.** **No `hnsw.iterative_scan`** (matters only after the first model upgrade — design note §5). **No event filter on the scan** (§3). **No retention policy.**
- **Every setting that decides who matches whom has no default** in code (`config.py` doctrine).
- **Ruff** line-length 100, `ANN` enforced outside tests. **Go: stdlib `testing` only, no mocking framework** (event-service README), hand-written fakes in `internal/testutil`, `-race -count=1 -p 1` when a database is up.
- **Event-service tiers by directory + env-var skip**, not build tags: unit = `internal/**`; integration = `tests/integration` (needs `DATABASE_URL`); smoke = `tests/smoke`.

## Decisions and corrections

| Item | Decision |
|---|---|
| Where the scan runs | The **worker**, triggered by a scan request the API enqueues after the registration commit. The API gains a send-only SQS client; it holds no consumer. |
| Result shape | A **new `presence` message**, not a reused result. Events' `checkJobKey` requires a result's key to equal `JobKey(event_id, photo_id)` exactly, so an invented key is refused; and reusing a photo's *real* key makes the result land, after which `ReplaceMatches` deletes every other user's row for that photo. |
| `ReplaceMatches` vs presence | Presence must survive a forward result that was produced before the registration. **A `source` column marks the row's origin**, and `ReplaceMatches` deletes only rows it owns. |
| The clock | The guard is **not** `updated_at <= processed_at`. `processed_at` is the peer's clock and `updated_at` is ours — the ledger's own comment says ordering must "compare like with like". A `source` column needs no clocks at all. |
| Presence and the ledger | **Presence never touches `processed_results`.** It is keyed on `job_key` alone, so a presence routed through `Record` would read as a stale duplicate for that key and be silently acknowledged. |
| Presence and photo status | **Presence changes no status.** The additive upsert is the whole write: no `MarkCompleted`, no transition. A photo the forward path failed stays failed. |
| §B4 "fresh identifiers or it will be read as a redelivery and dropped" | Backwards and dangerous — see the result-shape row. |
| §B2 "faces and ledger in one transaction" | Wrong for this codebase: `pipeline.py` is the detect stage only (orchestration is `indexer/sqs.py::JobConsumer._run`), and every repository function commits on its own. |
| §B1 `event_id uuid` / `photo_id uuid` in `event_faces` | **`Text`**, mirroring `processed_jobs`, which stores both as `Text` and the wire carries them as plain `str`. |
| Verification: mirror `test_matcher_integration.py` | It exists, **uncommitted** in this worktree. Its `settings` fixture (one object supplying the identity for both the stored row and the query) is the idiom to copy; its docstring records what went wrong without it. |

---

# Part A — face-recognition (Python)

## Task 1: `event_faces` table

**Files:** modify `database/models.py`; create `migrations/versions/002_event_faces.py`; test `tests/integration/test_migration.py`.

**Produces:** `database.models.EventFace`; table `event_faces`; CHECK `ck_event_faces_embedding_dim`; indexes `ix_event_faces_hnsw` (hnsw, `vector_cosine_ops`), `ix_event_faces_photo_id`, `ix_event_faces_event_id`.

Columns: `id` PK uuid · `event_id` Text · `photo_id` Text · `embedding` `VECTOR(128)` · the three identity-triple Texts · `created_at` timestamptz `server_default=func.now()`. Follow `UserFaceEmbedding`'s spelling (`mapped_column as Column`, explicit index-name literals). The migration writes literals and imports no live application code, like `001`. `002`'s docstring must say this is **not** the `event_faces` of `001`'s docstring, which named a table of the abandoned first sketch.

- [ ] **Step 1:** Failing tests in `tests/integration/test_migration.py`, following its existing HNSW assertion: `event_faces` exists with `vector_dims` 128; `ix_event_faces_hnsw` deparses with `USING hnsw` and `vector_cosine_ops`; no index uses `vector_l2_ops`; extend the upgrade→downgrade→upgrade round trip to cover `002`.
- [ ] **Step 2:** `uv run pytest tests/integration/test_migration.py -v` → FAIL, no such table.
- [ ] **Step 3:** Write the model and the revision.
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Commit `feat(face-recognition): store detected event faces for retroactive matching`.

## Task 2: The writer, called from the job pipeline

**Files:** modify `database/repositories.py`, `indexer/sqs.py`; test `tests/integration/test_repositories.py`, `tests/integration/test_pipeline.py`.

**Produces:** `async def replace_event_faces(session, *, event_id, photo_id, embeddings, model_name, model_version, preprocessing_version) -> None`.

Delete the photo's rows, insert the given ones, then one `session.commit()` — **that single commit is what makes the delete safe**: a failed insert rolls it back and the photo keeps the faces it had. No explicit `session.begin()`: this module's convention is statements-then-one-commit (`repositories.py`: "no unit-of-work beyond each write's own commit"), and the one call site commits in `claim_job` first, so nothing else is pending. Delete-first rather than insert-then-delete-stale, which needs `RETURNING id` for no atomicity gain.

Store **every** detected face, not only the unmatched ones — a face skipped because it matched user A is permanently invisible to a later registrant B.

Call it in `JobConsumer._run` **immediately after `detect_faces` returns and before `match_faces`**, inside the existing `try` that routes to `_settle_failure`. Before the publish, so a publish failure cannot leave the faces unstored.

- [ ] **Step 1:** Failing tests: two faces stored → two rows; a second call with three faces replaces them (old ids gone); a repeat call is idempotent. Then **the atomicity test**: store two faces, call again with an embedding the CHECK refuses, assert it raises *and* the photo still has its two original rows.
- [ ] **Step 2:** `uv run pytest tests/integration/test_repositories.py -v` → FAIL.
- [ ] **Step 3:** Implement; add `delete` to the `sqlalchemy` import and `EventFace` to the models import.
- [ ] **Step 4:** Same command → PASS.
- [ ] **Step 5:** Add the pipeline call; in `tests/integration/test_pipeline.py` assert a processed job leaves one `event_faces` row per detected face for its `photo_id`.
- [ ] **Step 6:** Commit `feat(face-recognition): write detected faces at ingest`.

## Task 3: The single indexed probe

**Files:** modify `database/repositories.py`; test `tests/integration/test_repositories.py`.

**Produces:** `async def nearest_event_faces(session, embedding, *, model_name, model_version, preprocessing_version, k) -> list[tuple[str, str, float]]` — `(event_id, photo_id, distance)`, nearest first, **not** distance-filtered.

```python
distance = EventFace.embedding.cosine_distance(embedding)
statement = (
    select(EventFace.event_id, EventFace.photo_id, distance.label("distance"))
    .where(EventFace.model_name == model_name,
           EventFace.model_version == model_version,
           EventFace.preprocessing_version == preprocessing_version)
    .order_by(distance)
    .limit(k)          # the caller's, and it grows; never a result cap
)
```

`ORDER BY distance` is what makes the query index-eligible — do not remove it. No distance `WHERE`: a range predicate plans as a Seq Scan and no setting changes that (design note §2). No `event_id` filter — a product decision, not a constraint (§3). No `IncompatibleVectorError`: an empty answer is legitimate for a user in no photograph, unlike `nearest_users` where it means the stored vectors are unusable.

- [ ] **Step 1:** Failing tests reusing the module's `vector()` helper and exact-fraction vectors: known distances come back nearest-first; a row under another `preprocessing_version` is absent; `k` bounds the answer; an empty table returns `[]`.
- [ ] **Step 2:** Run → FAIL. **Step 3:** Implement. **Step 4:** Run → PASS.
- [ ] **Step 5:** Commit `feat(face-recognition): add the indexed event-face probe`.

## Task 4: The scan — growing `k`, bounded, and loud

**Files:** create `indexer/retroactive.py`; modify `config.py`, `.env.example`, `docker-compose.yml`; test `tests/unit/indexer/test_retroactive.py`, `tests/integration/test_retroactive.py`.

**Produces:** `async def scan_faces(session, embedding, *, settings: Config) -> list[tuple[str, str, float]]`.

```python
START_K = 1000
GROWTH = 4

tolerance = settings.retroactive_max_distance
found, k = [], START_K
while True:
    rows = await nearest_event_faces(session, embedding, model_name=..., model_version=...,
                                     preprocessing_version=settings.recorded_preprocessing_version, k=k)
    found = [row for row in rows if row[2] <= tolerance]
    if len(rows) < k or (rows and rows[-1][2] > tolerance):
        return found                      # the table is exhausted, or everything inside is in hand
    if k >= settings.retroactive_max_probes:
        logger.warning(...)               # a silent early exit is the same class of failure as a fixed LIMIT
        return found
    k *= GROWTH
```

Settings beside `match_max_distance`: `retroactive_max_distance: float = Field(ge=0, le=2)` (**no default** — the reverse direction compares one face against every stored face, so false accepts scale with the table, and nothing has calibrated it) and `retroactive_max_probes: int = Field(default=1_000_000, ge=1)`.

- [ ] **Step 1:** Failing unit tests in the idiom of `tests/unit/indexer/test_matching.py` (hand-written `StubRepository` recording calls, installed via `monkeypatch.setattr(retroactive, "nearest_event_faces", …)`; settings from `config.model_copy(update=…)`): one probe when the answer is short; one probe when the k-th distance is past tolerance; `k` ×4 when exactly `k` rows are all inside; the tolerance applied in Python; the ceiling logging via `caplog`; the query carrying the configured triple and the **derived** `recorded_preprocessing_version`.
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** Implement; add both settings to `.env.example`, to `docker-compose.yml`'s API and worker `environment` in `MATCH_MAX_DISTANCE`'s `${VAR:-…}` form (a required setting with no compose value stops the container run at startup), to `REQUIRED` in `tests/unit/test_config.py`, and `RETROACTIVE_MAX_DISTANCE` to `tests/conftest.py`'s pinned `_TEST_ENV`.
- [ ] **Step 4:** `uv run pytest tests/ -m unit` → PASS.
- [ ] **Step 5:** Integration tests in `tests/integration/test_retroactive.py`, mirroring `test_repositories.py`'s fixtures and copying `test_matcher_integration.py`'s `settings` fixture. Cover: the scan finds what is stored and excludes past-tolerance faces; **3,000 faces inside tolerance against `START_K = 1000` all come back** (the guard that fails the day someone replaces the loop with one `LIMIT`); a **recall floor as a number** against brute-force ground truth, not equality (HNSW cannot promise equality; a pgvector upgrade that degrades recall must fail here); the ceiling returns and logs.
- [ ] **Step 6:** Run → PASS. **Step 7:** Commit `feat(face-recognition): add the retroactive scan with a growing limit`.

## Task 5: An explicit discriminator, and the two new message types

**Files:** modify `schemas/messages.py`, all fixtures under `schemas/fixtures/`, `docs/contracts.md`, `indexer/results.py`; test `tests/unit/test_contracts.py`, `tests/integration/test_contracts_e2e.py`.

**Produces:** `ScanRequestMessage`, `PresenceMessage`, `parse_job_queue_message(body) -> JobMessage | ScanRequestMessage`, `parse_results_queue_message(body) -> ResultMessage | PresenceMessage`. **Modifies:** `JobMessage` and `ResultMessage` each gain `message_type`.

```python
class ScanRequestMessage(BaseModel):
    model_config = ConfigDict(extra="forbid")
    message_type: Literal["scan_request"]
    schema_version: Literal["1.0"]
    user_id: UUID
    requested_at: int

class PresenceMessage(BaseModel):
    model_config = ConfigDict(extra="forbid")
    message_type: Literal["presence"]
    schema_version: Literal["1.0"]
    event_id: str
    photo_id: str
    user_id: UUID
    distance: float = Field(allow_inf_nan=False)
    matched_at: int
```

`_parse` reads `message_type` **before** choosing the model, the mirror of its `schema_version` read and for the same reason. An absent or unrecognised `message_type` is a `ContractError`; a fixed vocabulary means anything outside it is a payload in the field's place and is named, not quoted.

**`indexer/results.py` must pass `message_type="result"`** — `ResultMessage` gaining a required field breaks its only construction site. (Pre-flight ruling; the plan v1 missed this.)

- [ ] **Step 1:** Failing tests: every fixture round-trips through its declared parser; each invalid one raises; the dispatchers return the right type per queue; a body whose `message_type` is absent, unknown, or names a type from the other queue is refused and the failure names what it declared; keep the existing "no field is named `confidence`" assertion.
- [ ] **Step 2:** Run → FAIL.
- [ ] **Step 3:** Implement the models, the dispatch, the sweep of all 18 fixtures, and `results.py`.
- [ ] **Step 4:** `uv run pytest tests/ -m unit` → PASS.
- [ ] **Step 5:** `docs/contracts.md`: a section per new type, `message_type` documented as required on all four with which queue each rides, and the header corrected (the Events producer and consumer now exist). Record that `checkJobKey` requires a result's key to equal `JobKey(event_id, photo_id)` exactly — which is why presence is its own type — and that presence must **not** go through `processed_results` or `ReplaceMatches`.
- [ ] **Step 6:** Add a presence message and a scan request to `test_contracts_e2e.py`'s round-trip parametrisation.
- [ ] **Step 7:** Commit `feat(face-recognition): add scan-request and presence message contracts`.

## Task 6: Publishing presence

**Files:** create `indexer/presence.py`; test `tests/unit/indexer/test_presence.py`.

**Produces:** `async def publish_presence(*, publisher: Publisher, event_id, photo_id, user_id, distance) -> None`, reusing `results.py`'s `Publisher` protocol unchanged, so `SqsResultPublisher` sends it — no new transport. A publish failure propagates, for `results.py`'s stated reason: a scan whose messages never reached the queue must not be recorded as done.

- [ ] **Step 1:** Failing test in `test_results.py`'s idiom: the serialised body parses back as a `PresenceMessage` with the values handed in; `matched_at` is unix seconds.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** PASS.
- [ ] **Step 5:** Commit `feat(face-recognition): publish presence messages`.

## Task 7: The API enqueues a scan request

**Files:** modify `main.py`, `api/deps.py`, `api/signup.py`; test `tests/unit/api/test_signup.py`, `tests/unit/api/test_main.py`, `tests/unit/api/test_deps.py`, `tests/integration/test_signup.py`.

**Produces:** `app.state.scan_requester` and `ScanRequesterDep`.

The API has no queue client today. It gains a **send-only** one: an `aiobotocore` SQS client and a thin callable that puts a serialised `ScanRequestMessage` on `sqs_job_queue_url`. No consumer, no results-queue client. Built in `main.py`'s lifespan, closed on shutdown beside `jwks.aclose()`.

`register_face` calls it after `_store` — so the vector is committed before anything is asked about it — and **the response does not wait on the scan**: a failure to enqueue is logged and swallowed, and the response stays `201`. A missed scan is a missed scan, not a failed registration.

**The hand-built test apps must gain the stub** — `test_main.py:308-317` and `test_deps.py:38-40` fill `app.state` by hand, and their routes now depend on the new provider. (Pre-flight ruling; v1 missed this.)

- [ ] **Step 1:** Failing tests: a stub requester records one call with the registering `user_id`; a requester that raises leaves `201` and the embedding stored; integration — a registration leaves one message on a uniquely-named job queue whose body parses as a `ScanRequestMessage`.
- [ ] **Step 2:** FAIL. **Step 3:** Implement, including the two test-app fixtures. **Step 4:** `-m unit` and `-m integration` → PASS.
- [ ] **Step 5:** Commit `feat(face-recognition): enqueue a retroactive scan when a user registers`.

## Task 8: The worker runs the scan

**Files:** modify `indexer/sqs.py`, `database/repositories.py`; test `tests/unit/indexer/test_sqs.py`, `tests/integration/test_retroactive.py`.

`_process` parses and branches **before the ledger** — a scan request has no `job_key`, so `claim_job` must never see it:

```python
if isinstance(message, ScanRequestMessage):
    await self._scan(session, message)
    return
```

`_scan` reads the user's embedding and triple (a new `registered_user(session, user_id)` read in `repositories.py`), runs `scan_faces`, publishes one `PresenceMessage` per returned row, and deletes the message only after the last publish. A user who vanished between request and scan is acknowledged, not an error. A transient failure publishes nothing and deletes nothing, so redelivery retries — safe, because the presence upsert is idempotent.

- [ ] **Step 1:** Failing unit tests: a scan request is handled with **no** `claim_job` call; a missing user is acknowledged; a transient publish failure leaves the message undeleted; one publish per matched row.
- [ ] **Step 2:** FAIL. **Step 3:** Implement. **Step 4:** `-m unit` → PASS.
- [ ] **Step 5:** End-to-end in `test_retroactive.py`, following `test_worker_e2e.py`: seed `event_faces`, register through the app, drive the worker against LocalStack, assert a `PresenceMessage` naming that user and photo; replay the same scan request and assert idempotence at the photo/user level.
- [ ] **Step 6:** PASS. **Step 7:** Commit `feat(face-recognition): scan for a new user's photographs in the worker`.

## Task 9: face-recognition documentation

**Files:** `README.md`.

**The README promises the opposite of this feature.** "What is never kept, in any sink" says the service never stores "a photo, a crop or an event face", and names the database sink as holding one row per registered user and the job ledger. A stored event face is now exactly what is stored. **Rewrite, don't append** — a reader deploying this decides about biometric data on that paragraph.

Also: the event pipeline (a job now writes one row per detected face); Configuration (both new settings, `retroactive_max_distance` in the no-default table); Limitations (retention is unbounded; the DPDP Act 2023 question is open — design note §6); the contents table.

- [ ] **Step 1:** Rewrite the sink section. **Step 2:** Update the rest.
- [ ] **Step 3:** `uv run pytest tests/unit/test_config.py -v` — it reads the shipped tolerance out of README prose with an anchored regex, so it catches a README edit that broke a documented number.
- [ ] **Step 4:** Commit `docs(face-recognition): the service now stores event faces`.

---

# Part B — event-service (Go)

## Task 10: `message_type` in the contract

**Files:** modify `internal/contract/contract.go`; modify `internal/service/events.go`, `internal/service/reconcile.go` (the three `contract.Job{…}` construction sites); vendor fixtures; test `internal/contract/contract_test.go`.

**Produces:** `MessageTypeJob/…ScanRequest/…Result/…Presence` constants; `Job` and `Result` each gain `MessageType string \`json:"message_type"\``.

`jobFields` and `resultFields` each gain `"message_type"`; `DecodeJob` and `DecodeResult` read it and refuse a value that is not their own — the same guard shape `checkVersion` uses, and for the same reason: a body must be read as the type it declares, not as whichever decoder happened to see it first.

**The vendored fixtures must be re-copied**, per `contract_test.go`'s own instruction: `cp ../../face-recognition/schemas/fixtures/*.json tests/testdata/contract/` from the repository root. `TestEveryFixtureIsCoveredByThisModule` globs that directory and fails on any file no case reads, so Task 5's new fixtures force new cases here — including a `decodeScanRequest` adapter for a message this service never receives. That adapter is not dead weight: the vendoring rule exists to hold both implementations to the same bytes.

- [ ] **Step 1:** Failing tests: a valid fixture decodes with `MessageType` set; a result carrying `message_type: "presence"` is refused naming `message_type`; a body with no `message_type` is refused. Add the `scan_request` fixtures to the case table via a `decodeScanRequest` adapter.
- [ ] **Step 2:** `cd services/event-service && go test ./internal/contract -race -count=1` → FAIL.
- [ ] **Step 3:** Implement the constants, the two struct fields, the two allow-list entries, the two reads, and the three construction sites; re-copy the fixtures.
- [ ] **Step 4:** `go build ./... && go test ./... -race -count=1 -p 1` → PASS.
- [ ] **Step 5:** Commit `feat(event-service): carry an explicit message type on both messages`.

## Task 11: The `presence` message and a decode that dispatches

**Files:** modify `internal/contract/contract.go`; vendor fixtures; test `internal/contract/contract_test.go`.

**Produces:**

```go
type Presence struct {
    SchemaVersion string    `json:"schema_version"`
    MessageType   string    `json:"message_type"`
    EventID       uuid.UUID `json:"event_id"`
    PhotoID       uuid.UUID `json:"photo_id"`
    UserID        uuid.UUID `json:"user_id"`
    Distance      float64   `json:"distance"`
    MatchedAt     int64     `json:"matched_at"`
}

// Message is one body off the results queue, as whichever type it declared.
// Exactly one of the two pointers is set: DecodeMessage reads message_type
// before anything else and validates the body against that type alone.
type Message struct {
    Result   *Result
    Presence *Presence
}

func (m Message) Kind() string        // "result" or "presence"
func (m Message) JobKey() string      // "" for a presence — there is no job
func (m Message) PhotoID() uuid.UUID  // what every log line on the path correlates by
```

`presenceFields = []string{"schema_version","message_type","event_id","photo_id","user_id","distance","matched_at"}`, and `DecodePresence` mirrors `DecodeResult`'s hand-rolled validation: `only(obj, presenceFields...)`, `checkVersion`, ids via `id(...)`, the distance refused when NaN/infinite the way `match` refuses one, `matched_at` through a plausibility check equivalent to `checkProcessedAt`.

There is **no `job_key`** and `checkJobKey` is not called: the key's whole purpose is that a consumer resolves a photo by looking it up, and a presence already carries the photo's id.

- [ ] **Step 1:** Failing tests: `presence_valid.json` decodes field by field; each invalid fixture draws its own code and field; `DecodeMessage` returns the right arm per declared type; a body with an unknown `message_type` is refused naming it; a result body is **not** decoded as a presence and vice versa.
- [ ] **Step 2:** FAIL. **Step 3:** Implement; add the fixtures to the case table.
- [ ] **Step 4:** `go test ./internal/contract -race -count=1` → PASS.
- [ ] **Step 5:** Commit `feat(event-service): decode a presence message off the results queue`.

## Task 12: The results consumer carries both types

**Files:** modify `internal/queue/queue.go`, `internal/app/app.go`; test `internal/queue/queue_test.go`.

Three signatures are typed to `contract.Result` today and all three move to `contract.Message`: the `Client.decode` field, `ResultHandler`, and the handler `app.go` builds. `applyResult`'s five log lines read `result.JobKey`/`result.PhotoID` and now read `message.JobKey()`/`message.PhotoID()` — a presence logs an empty `job_key`, which is truthful.

`queue_test.go`'s `decode` override and `handleReturning` helper are updated with it; the fake-SQS idiom, the fixtures, and every acknowledgement assertion stay exactly as they are.

- [ ] **Step 1:** Failing tests: a presence body is delivered to the handler and acknowledged on success; a permanent refusal from a presence handler is acknowledged; a transient one is left for redelivery; a presence at the redrive limit goes to the DLQ with the same log shape as a result.
- [ ] **Step 2:** `go test ./internal/queue -race -count=1` → FAIL.
- [ ] **Step 3:** Implement the seam change and `app.go`'s switch: `msg.Result != nil` → `ApplyResult`, else → `ApplyPresence`.
- [ ] **Step 4:** `go test ./internal/queue ./internal/app -race -count=1` → PASS.
- [ ] **Step 5:** Commit `feat(event-service): consume a second message type off the results queue`.

## Task 13: `photo_faces.source`, and a `ReplaceMatches` that keeps what it does not own

**Files:** modify `internal/models/photo_face.go`, `internal/repository/photo_face_repository.go`, `internal/interfaces/interface.go`, `internal/testutil/fakes.go`, `internal/service/results.go`; test `tests/integration/repository_test.go`, `internal/service/apply_result_test.go`.

`PhotoFace` gains `Source string \`json:"source" gorm:"not null;default:result"\`` — `AutoMigrate` adds it, and existing rows take the default. `Match` (the models type) stays `{UserID, Distance}`: the source is the writer's, not the result's.

`ReplaceMatches` deletes `WHERE photo_id = ? AND user_id NOT IN ? AND source = 'result'`. It owns only the rows it wrote, so a presence row — written after this result was produced, by a scan that ran after the user registered — survives a forward result that could not have known about them.

**Why not `updated_at <= processed_at`:** `processed_at` is the peer's clock (the ledger's comment is explicit that ordering must "compare like with like") and `updated_at` is this service's. A `source` column answers the same question without comparing two machines' clocks at all.

**Produces:** `AddMatch(ctx, photoID, eventID uuid.UUID, match models.Match) error` on `interfaces.PhotoFaceRepository`, implemented beside `ReplaceMatches` as the same `clause.OnConflict{Columns: photo_id,user_id, DoUpdates: distance, updated_at}` upsert with the delete removed and `Source: "presence"` on the row.

- [ ] **Step 1:** Failing tests in `tests/integration/repository_test.go` (it already has `newFixture` and a `matches` reader): a presence row survives a `ReplaceMatches` that does not list its user; a `ReplaceMatches` still removes a *result* row its new list omits; `AddMatch` twice for one pair leaves one row with the newer distance.
- [ ] **Step 2:** FAIL. **Step 3:** Implement, including `FakeFaces`'s new method and its compile-time assertion (`_ interfaces.PhotoFaceRepository = (*FakeFaces)(nil)`) and the `ReplaceMatches` call site in `results.go`.
- [ ] **Step 4:** `go test ./... -race -count=1 -p 1` with `DATABASE_URL` set → PASS.
- [ ] **Step 5:** Commit `feat(event-service): let a forward result keep rows it does not own`.

## Task 14: Applying a presence

**Files:** modify `internal/service/results.go`, `internal/app/app.go`; test `internal/service/apply_presence_test.go` (new).

**Produces:** `func (s *EventService) ApplyPresence(ctx context.Context, presence contract.Presence) error`.

The order mirrors `ApplyResult`'s but is shorter, and the differences are the design:

1. **Find the photo by id** (`photos.FindByID`). Absent → `refusal("unknown_photo", "photo_id")`, permanent: a photo is created before its job is published, so a missing one means the row is gone and redelivery cannot bring it back.
2. **Cross-check the event.** `photo.EventID != presence.EventID` → `refusal("identifier_mismatch", "photo_id")`, exactly as `ApplyResult` does — the pair is the peer's copy of what this service stored.
3. **Upsert.** `s.faces.AddMatch(ctx, photo.ID, photo.EventID, models.Match{UserID: presence.UserID, Distance: presence.Distance})`.
4. **Nothing else.** No `processed_results` row — the ledger is keyed on `job_key`, which a presence does not have, and routing it through `Record` would read as a stale duplicate for that key and be silently acknowledged. No status change — the additive upsert is the whole write, so a photo the forward path failed stays failed and a photo still in flight simply gains a row.

Idempotent by construction: the upsert's conflict target is `(photo_id, user_id)`, so a redelivery corrects a distance rather than adding a row.

- [ ] **Step 1:** Failing tests in `internal/service/apply_presence_test.go`, in `apply_result_test.go`'s idiom (`newApplyFixture`, `testutil.FakePhotos/FakeFaces`): one match stored for the right photo and event; the distance carried through untouched; **no** `photos.Completed` and **no** `results.Recorded`; an unknown photo refuses `unknown_photo`; a photo of another event refuses `identifier_mismatch`; a presence for a `failed` photo still stores the match and changes no status.
- [ ] **Step 2:** FAIL. **Step 3:** Implement `ApplyPresence` and wire it in `app.go`.
- [ ] **Step 4:** `go test ./internal/service ./internal/app -race -count=1` → PASS.
- [ ] **Step 5:** Commit `feat(event-service): apply a retroactive presence match`.

## Task 15: event-service documentation

**Files:** `README.md`, `ROADMAP.md` (only if it records the gap).

The README says the two services "exchange two SQS messages" and that the consumer/applier of a match is the result handler. It now exchanges four, and a presence is applied additively. Correct both, and say plainly that a presence never moves a photo's status and never enters the ledger.

- [ ] **Step 1:** Update the boundary paragraph and add a short "a retroactive match" subsection.
- [ ] **Step 2:** Commit `docs(event-service): record the presence message`.

## Task 16: The contract document, both directions

**Files:** `services/face-recognition/docs/contracts.md`.

Owned by face-recognition but authoritative for both (event-service's README says so). Task 5 wrote the four message types and `message_type`; this task adds what Part B established and what only the Go side knows: the `source` column and why the guard is not a clock comparison, that presence never enters `processed_results`, that presence changes no photo status, and the exact refusal codes (`unknown_photo`, `identifier_mismatch`) a peer will see.

- [ ] **Step 1:** Add the section. **Step 2:** Commit `docs: the presence path in the queue contract`.

---

## Verification

- `cd services/face-recognition && uv run pytest tests/ -m unit` then `-m integration` (needs the test stack) then `-m smoke`.
- `uv run pytest tests/ --collect-only -q --no-cov -m "not unit and not integration and not smoke"` → must exit 5 (CI's own check that every test is in a group).
- `uv run ruff check . && uv run ruff format --check .`
- `cd services/event-service && go test ./... -race -count=1 -p 1` with `DATABASE_URL` set — `-p 1` is mandatory when a database is up (three packages AutoMigrate the same one).
- `docker compose -p smartdrive -f services/event-service/docker-compose.yml --profile test run --rm --build event-test` is the CI form.
- **End to end, by hand:** bring up the stack; create the queues; `alembic upgrade head`; publish one job for a photo and let the worker store its faces; register a user whose face is in that photo; read the presence message off the results queue; let event-service apply it; then `GET /api/events` as that user and confirm the event appears. That last read is the only evidence the two directions agree — a presence in the queue is not a photograph on a screen.

## Review Focus

1. **A user in more photographs than the first probe returns.** The 3,000-against-`k=1000` test fails the day someone replaces the loop with one `LIMIT` — Task 4.
2. **A presence the forward path would have wiped.** A result produced before the registration must not remove the row — Task 13.
3. **A presence replayed.** The upsert is the idempotence; no ledger row is written — Task 14.
4. **A body declaring a type it is not.** `message_type` picks the decoder on both sides, and a failure names what the body declared — Tasks A5 and B2.
5. **A face write that fails partway.** The delete rolls back with the insert — Task 2.
6. **Registration when enqueueing fails.** Still `201` — Task 7.
7. **A user who appears in nothing.** Nothing published, request acknowledged — Tasks A4, A8.
8. **A face stored under another identity.** Filtered, invisible, and not an error — Tasks A3, A4.

## Risks

- **Retention is unbounded by decision.** `event_faces` stores biometric data about people who have not registered, and nothing deletes it. DPDP Act 2023 is unaddressed (design note §6).
- **`retroactive_max_distance` is uncalibrated.** The reverse direction's false accepts scale with the table; the only measurement in the repository is 30 background patches of one photograph. No default ships on purpose.
- **A presence can never be withdrawn.** Nothing removes a `source = 'presence'` row — not a reprocess, not a later result. A false accept from the scan is permanent until someone deletes the row. That is the cost of making these rows survive the forward path, and it is worth stating in `contracts.md`.
- **The scan is O(table) at the tail**, under a 15-second statement timeout per probe.
- **The API gains a queue client**, and this README draws the process split as "the bucket is read by the worker alone". Task 9 must state the exception.
