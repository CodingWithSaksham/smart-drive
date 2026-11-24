# Implementation plan: retroactive event-photo matching

Handoff document. Read `services/face-recognition/docs/retroactive-matching.md` first —
it carries the reasoning and every measurement this plan leans on. This document says
*what to build*, not *why*.

## The feature in one paragraph

A user who registers after an event must still see that event's photographs. Visibility
is already derived from Events' `photo_faces` table — a user sees an event when a row
links them to one of its photos — so the feature reduces to: **produce those rows for
photographs processed before the user registered.** No album needs storing and Events'
schema needs no change.

## Before you start: resolve these two

1. **Which branch.** `services/event-service/` is a full Go implementation on the
   unmerged branch `pr-23-events` (32 commits ahead of `main`, worktree at
   `.claude/worktrees/pr23-events`), and a compose-file placeholder on `main`. Most of
   the work below lands in **face-recognition**, which is the same on both. Decide
   whether face-recognition changes go to `main` and Events changes to `pr-23-events`,
   or whether this is built on top of `pr-23-events` as one branch.
2. **The ledger question in §B4.** It is the one thing that can force a new message
   type rather than reusing the existing result contract. Resolve it before writing
   the publisher.

## Where the work lands

| Service | Change |
|---|---|
| `face-recognition` | New table, a writer at ingest, the scan, the publisher. Most of the work. |
| `event-service` | Accept a retroactive result. Possibly nothing, if §B4 reuses the existing path. |

## B1. Schema

Alembic migration `migrations/versions/002_event_faces.py`, following
`migrations/versions/001_initial.py`. **This service uses alembic, not `AutoMigrate`** —
the `create-migration` skill is for the Go services and does not apply here.

Model beside `UserFaceEmbedding` in `database/models.py`:

```
event_faces
  id                      primary key
  event_id                uuid, not null, indexed   -- from the job message
  photo_id                uuid, not null, indexed   -- from the job message
  embedding               vector(128), not null
  model_name              text, not null            -- the identity triple, exactly as
  model_version           text, not null            -- user_face_embeddings carries it
  preprocessing_version   text, not null
  created_at              timestamptz
```

- **HNSW index with `vector_cosine_ops`**, mirroring `database/models.py`'s index on
  `user_face_embeddings`. The scan needs it.
- **B-tree indexes on `photo_id`** (the replace-on-reprocess path) and `event_id`
  (deletion). Neither is for the scan.
- The triple is stored for the same reason `user_face_embeddings` stores it: a vector
  is only comparable within one identity, and it is also the filter the scan runs under.

**Store every detected face, not only the unmatched ones.** Skipping a face because it
matched user A at ingest makes it invisible to a later registrant B who also matches
it, permanently.

## B2. Writer at ingest

New function in `database/repositories.py` beside `upsert_embedding`:

```python
async def replace_event_faces(
    session, *, event_id, photo_id, embeddings, model_name, model_version,
    preprocessing_version,
) -> None
```

Deletes the photograph's rows and inserts the given ones, so a redelivered job is
idempotent **without needing a face ordinal**. `DetectedFace` deliberately carries no
ordinal (`indexer/inference.py`: *"the order of the list it arrives in is what carries
the ordinal"*) — replace-by-photo gets idempotency without reintroducing one.

Call it from `indexer/pipeline.py`'s result-assembly path, after `detect_faces` and
before the pipeline commits, so the faces and the `processed_jobs` ledger row land in
one transaction.

## B3. The scan

New function in `database/repositories.py`, beside `nearest_users`:

```python
async def photos_showing(session, embedding, *, settings, tolerance) -> list[tuple[UUID, UUID, float]]
```

Returning `(event_id, photo_id, distance)`, every face within `tolerance`.

**Indexed top-`k` with a growing `k`. No fixed cap, and no range predicate:**

```sql
-- One probe of the loop. The index is used only in this form.
SELECT event_id, photo_id, embedding <=> :query AS distance
FROM event_faces
WHERE model_name = :name
  AND model_version = :version
  AND preprocessing_version = :preprocessed
ORDER BY distance
LIMIT :k;
```

```
k = 1000
loop:
    rows = <the query above>
    keep = [r for r in rows if r.distance <= tolerance]
    if len(rows) < k:                        break   # the table is exhausted
    if rows[-1].distance > tolerance:         break   # everything inside is in hand
    k *= 4
    if k > MAX_PROBES:                        break   # bounded — log that it was hit
```

- **The `LIMIT` grows; it never becomes a result cap.** A fixed `LIMIT` is *systematic*
  truncation — rows arrive sorted by distance, so the cut correlates with event and
  lighting, and a user can lose every photograph from one event while the result reads
  as a success. Say this in the docstring: a fixed `LIMIT` is the simplification
  someone will reach for, and its damage is invisible.
- **`ORDER BY distance` is required** — it is what makes the query index-eligible. Do
  not remove it.
- **Hitting `MAX_PROBES` must log.** A silent early exit is the same class of failure
  as a fixed `LIMIT`.
- **Take the tolerance from `Config`, not a literal**, as `nearest_users` takes
  `match_max_distance`. If the reverse direction gets its own setting, give it **no
  default** — `config.py`'s rule is that the deployment owns the tolerance.
- **Do not add `hnsw.iterative_scan` yet.** It matters only once the identity triple
  post-filters, which is after the first model upgrade — §5 of the design note.

## B4. Trigger and publish

`api/signup.py` already stores the new user's vector. After it commits, run the scan and
publish the result.

**Try to reuse the existing result path.** `photo_faces` upserts on `(PhotoID, UserID)`,
so a second result for the same photograph *adds* rows rather than duplicating them.
The obstacle is the job ledger: `processed_jobs` is keyed by `job_key` and Events has its
own `processed_result` model, so a retroactive result needs **fresh** identifiers or it
will be read as a redelivery and dropped. Determine which before building; a new message
type under `docs/contracts.md` is the fallback.

**Do not block registration on the scan.** It is a background step; the signup response
should not wait on it.

## B5. Deliberately not built

- No fixed `LIMIT`; the cap grows until the tolerance bounds the result.
- No range predicate on `embedding` — measured to forgo the index.
- No event filter on the scan — a product choice now, not a correctness constraint.
- No `hnsw.iterative_scan` — see §5 of the design note.
- No retention policy (an open input, §6 of the design note).
- No change to `photo_faces`.

## Verification

- **The scan against real pgvector.** Add an integration module following
  `tests/integration/test_matcher_integration.py`, including its `settings` fixture that
  supplies the identity for both the stored row and the query so the two cannot drift.
  Store faces, scan, assert the photo ids come back; assert a face outside tolerance is
  excluded.
- **The loop grows past its first probe.** Store more faces within tolerance than the
  starting `k` — say 3,000 against `k = 1000` — and assert **all** come back. This is
  the guard that matters: it fails the moment someone replaces the loop with a single
  `LIMIT`.
- **The loop terminates, and says so when it cannot.** Assert it exits both ways, and
  that hitting the probe ceiling logs.
- **Recall has a floor.** An index cannot promise equality with a brute-force result, so
  assert a **recall floor** as a number against computed ground truth — not exact
  equality. A pgvector upgrade that degrades recall should fail the test, not silently
  drop photographs.
- **The writer is idempotent.** The same photograph submitted twice leaves one row per
  face.
- `uv run --frozen pytest tests/ -m unit`, `-m integration`, `-m smoke`; `ruff check`
  and `ruff format --check`.
- **On `pr-23-events`:** `go test ./...` in `services/event-service` if the result path
  changes there.

## Risks

- **`pr-23-events` is unmerged and 32 commits ahead.** Everything about Events here is
  read from that branch. If it is rebased or reworked, re-check the boundary and the
  `photo_faces` shape before starting.
- **The ledger question in §B4 is unresolved** and is the main thing that could force a
  new contract.
- **The scan is O(table) per registration at the tail.** For a typical user it is one
  indexed query; a user appearing in tens of thousands of photographs grows `k` towards
  the table size. That is the correct behaviour, not a bug, but it needs measuring at
  realistic size rather than assuming.
- **Retention and consent are open legal questions.** The design note names India's DPDP
  Act 2023 as the governing regime and explicitly does not answer it. Do not build the
  table on the assumption that it has been answered.
- **The 3 TB figure is the product owner's, not measured.** The vector-corpus estimate
  derives from ~3 MB per photograph at two faces each; recompute if either is different.
