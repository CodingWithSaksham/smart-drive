# event-service: findings from the retroactive-matching review

Cleanup work for `services/event-service`, taken from a whole-branch review of the
retroactive-matching branch (`fix/matcher-integration-tests`, head `4bbfc3f`).

Every item below is **pre-existing** — it lives on `main` / `pr-23-events` and has
nothing to do with retroactive matching or the `presence` message. That is why it is
not being fixed on that branch: mixing it in would make a feature diff unreviewable.

Suggested branch: `refactor/event-service-cleanup`.

## Ground rules for whoever picks this up

- **Tests:** stdlib `testing` only, no mocking framework. Hand-written fakes live in
  `internal/testutil`.
- **Tiers** are by directory plus an env-var skip: unit = `internal/**`; integration =
  `tests/integration` (needs `DATABASE_URL`); smoke = `tests/smoke`. `-p 1` is
  mandatory when a database is up — three packages `AutoMigrate` the same database.
- **Schema** is `AutoMigrate` in `internal/database/postgres.go`; there are no
  migration files in this service.
- Commits are allowed; **never push, never merge**, and **never add AI attribution**
  (no `Co-Authored-By`, no "Generated with Claude Code", nothing in a comment).
- Run `go build ./... && go vet ./... && go test ./... -race -count=1 -p 1`.

---

## 1. `FakeResults` keeps one triple, not one row per job key

`internal/testutil/fakes.go:123`

The fake holds a single `Latest` / `Seen` / `Unapplied` triple while its own docstring
claims it "keeps one timestamp per job key, which is exactly the rule the real one
enforces". It therefore **refuses deliveries the real ledger applies**.

Failure: `Record(jobA, photoA, 10:00)` → `MarkApplied(jobA)` → `Record(jobB, photoB, 09:00)`.
`newer` is false, `retryOfClaim` is false, so the duplicate branch fires and `ApplyResult`
returns early at `results.go:74-78` — **photoB never reaches `ReplaceMatches` or
`MarkCompleted`**. In Postgres, jobB has no row, the INSERT lands, and the result is
applied. The ledger's core guarantee (one row per job key) and the tests that pin it
are not the same rule.

Fix: keep a map keyed by job key, and make the fake's duplicate/retry decisions read
that map the way `processed_result_repository.go` reads its table.

## 2. `FakePhotos.FindByJobKey` and `FakeEvents.FindByID` ignore their argument

`internal/testutil/fakes.go:398`

Both discard the key/id they are handed and answer the one row they hold, so the
correlation and not-found paths cannot fail in the unit tier.

Failure: `ApplyResult` for job key K2 while the fake holds a photo whose key is K1 —
the fake returns that photo, `photo.ID == result.PhotoID` still holds, and the result
is applied. The real `First(&photo, "job_key = ?", jobKey)` (`photo_repository.go:44`)
answers `ErrPhotoNotFound` and the service refuses `unknown_job_key`. Likewise
`GET /v1/<some other uuid>` resolves to the held event and answers 200 where the real
`Where("events.id = ?", id)` answers 404.

**A service that looked results or events up under the wrong key passes every unit
test.** This is the highest-value item on the list.

Fix: store rows in a map keyed the way the real repository is keyed, and answer
not-found for a key that is absent.

## 3. `FakeEvents.List` returns nil where the real one returns an empty slice

`internal/testutil/fakes.go:261`

`event_repository.go:99` returns `make([]models.Event, 0, limit)`; the fake returns the
unset `Listed` field. The handler wraps it (`handlers/events.go:154`) in a struct whose
field is tagged `json:"events"`, and **a nil slice marshals to `null`** — so a listing
written against `testutil.Router`'s `&FakeEvents{}` encodes `{"events":null,"total":0}`
where the service answers `{"events":[],"total":0}`.

`FakePhotos.ListByEvent` and `ListChangedSince` share the pattern.

Fix: initialise to `[]models.Event{}` / `[]models.Photo{}`.

## 4. The reconciler's sweep filters on two unindexed columns

`internal/repository/photo_repository.go:123`

`models.Photo` tags only `event_id` and `job_key` with `index`. The reconciler runs
`Where("status IN ?").Where("updated_at < ?").Order("updated_at")` every 5 minutes
(`reconcileInterval`) to find the normally-zero rows left `uploaded` for over ten
minutes — so **every sweep reads and sorts every photo row ever written**.

Fix: `index(status, updated_at)`, or a partial index `WHERE status = 'uploaded'`.
Note this is a `AutoMigrate`-visible model change; check what it does to an existing
table before assuming it is free.

## 5. Every authenticated request re-parses the RSA key from Redis

`internal/service/jwks_service.go:256`

`middleware.JWT` calls `PublicKey` per request → `cachedKeys` → `HGetAll` of a hash
whose members are base64 moduli, then `json.Unmarshal`, `validateKey`, two base64
decodes and **two `big.Int` allocations of a 2048-bit modulus**. At 1,000 req/s that is
1,000 Redis round trips and 1,000 key parses per second for a value that changes at
most once per 15-minute refresh tick.

Fix: keep a parsed `map[string]*rsa.PublicKey` swapped atomically by `Refresh`, with
the Redis hash remaining the cross-replica source of truth.

## 6. `ReplaceMatches` assumes the result's `matches` are ranked by ascending distance

`internal/repository/photo_face_repository.go:47`

The dedup keeps the first sighting ("the first sighting of a user is the one that
placed them"), so for a result naming one user twice with the worse distance first, the
**stored distance is the worse one**. Neither `contracts.md` nor `DecodeResult` states or
enforces the ordering — `contract.go:894` validates fields but not order, and the
contract test only asserts the fixtures happen to be ranked.

It holds today because the peer's `match_faces` sorts. That is an assumption written on
the consumer side and recorded nowhere on the wire.

Fix: either sort defensively on receipt, or state the ordering as a contract requirement
and assert it in the contract test.

## 7. `AddMatch` and `ReplaceMatches` write the same row literal twice

`internal/repository/photo_face_repository.go:125`

Both build the same nine-field `models.PhotoFace` (differing only in `Source`) and hand
it to the same `clause.OnConflict{Columns: photo_id/user_id, DoUpdates: distance, updated_at}`.
The identity of a match and the columns a redelivery may correct are stated twice, so a
change to the conflict target or to the source constants can be applied to one path only
— the exact invariant both docstrings say must hold.

Fix: one private upsert helper serving both, with `Source` as its parameter.

## 8. `DecodeResult` repeats `DecodeJob`'s correlation block verbatim

`internal/contract/contract.go:457`

The `job_key` / `event_id` / `photo_id` read-and-check plus the `checkJobKey`
cross-check are written twice (`DecodeJob` 404-414, `DecodeResult` 457-467), each behind
an identical `object → checkVersion → checkMessageType → only` prologue (386-399 vs
439-452).

A new rule on the correlation triple — a length bound, a different reason text — lands
in one decoder only, so **the same malformed body is accepted off one queue and refused
off the other**.

Fix: one `correlate(obj)` helper, in the shape of the existing `field` / `id` / `checkBare`.

## 9. The reconciler re-assembles the same `contract.Job` the confirmation path builds

`internal/service/reconcile.go:200`

`reconcile.go:200-224` and `events.go:686-712` build the same eight-field `contract.Job`
and then call `PublishJob` followed by `MarkQueued` — but the confirmation path
additionally special-cases `ErrIllegalTransition` on the mark.

A field added to the contract, or a change to the key convention, has to be made twice;
**the copy that is missed publishes a message the peer refuses, from the recovery path
that exists for photographs nobody is watching.**

Fix: one `jobFor(photo)` / `publishJob` helper serving both.

## 10. `ConfigureCORS` hides the service's only correlation handle

`internal/middleware/cors.go:48`

`ExposeHeaders: []string{}`, on the reasoning that only rate-limit headers could be
advertised. But `app.go:436` registers `requestid.New()`, and
`router_test.go:76` (`TestTheRouterPutsTheRequestIDOnTheResponse`) reads `X-Request-Id`
off every response. With no `Access-Control-Expose-Headers`, **a browser cannot read it**:
the SPA gets a 500, calls `response.headers.get('x-request-id')`, gets `null`, and the
user cannot quote the id an operator would grep for.

Fix: add `X-Request-Id` to `ExposeHeaders`.

## 11. Unit tests live beside the code, contradicting `CLAUDE.md`

`internal/handlers/events_handler_test.go:1`

`CLAUDE.md` states: *"Tests: `tests/unit` (testify mocks of interfaces, httptest + fiber)
vs `tests/integration` (testcontainers postgres/redis). Use the `gen-test` skill."*
`services/event-service/tests/` contains only `integration/`, `smoke/` and `testdata/` —
no `unit/` — and the unit tests sit in `internal/` (`package handlers_test`). `go.mod`
has neither testify nor testcontainers, and `internal/testutil/fakes.go:35` says "The
fakes below are hand-written."

The service's own README documents the opposite choice, so this is a **deliberate
departure from a rule that was never amended**.

Fix: this one is a decision, not a code change. Either moves the tests and adopt
testify/testcontainers, or amend `CLAUDE.md` to record the service's actual convention.
Do not silently pick one.

---

## Deliberately not on this list

- **`event_faces` lifecycle** — a face-recognition concern, tracked separately.
- **`schema_version` still `"1.0"` while `message_type` became required** — ruled
  documentation-only and left alone.
- **Anything in `internal/testutil` that the `presence` message touched** — the `Add*`
  block on `FakeFaces` was added for retroactive matching and is covered by that
  branch's reviews.
