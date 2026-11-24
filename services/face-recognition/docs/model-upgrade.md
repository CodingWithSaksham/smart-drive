# Upgrading the face model

Read this before changing anything that decides **how a face vector is produced**:
`FACE_MODEL_NAME`, `FACE_MODEL_VERSION`, `FACE_PREPROCESSING_VERSION`,
`FACE_DETECTION_MODEL`, `NUM_JITTERS`, the encoder's alignment model in
`indexer/inference.py`, or the width of the `embedding` column.

This is the one change in the service that can silently corrupt every match in
the system. It is also the one change that cannot be undone from inside the
service, because the vectors are all the service kept.

---

## 1. The rule

Two face vectors may be compared only when the same encoder produced them.

A cosine distance between vectors from two different encoders is still an
ordinary number — it lands in `[0, 2]`, it orders the rows, and the matcher
reports it as a match with no error anywhere. So an index holding vectors from
two encodings does not fail: it returns wrong people, with distances that look
exactly like right ones. Nothing in this service can detect that afterwards.

Everything below follows from one sentence:

> Any change to how vectors are produced is made **together with** a bump of the
> identity those vectors are recorded under, and it is rolled out to **every**
> process at once.

### One-time note: landing this version is itself an identity change

A release that introduces the derived preprocessing version (§4) changes what
rows record, from `"1.0"` to `"1.0+det=hog+jit=1"` — and a changed value is a
changed identity, even though no vector moved. Every row already in the index
becomes unreachable the moment that release is deployed: matching finds no row of
the deployed identity, so the first jobs holding a face fail permanently with
`incompatible_vector`, and every user has to register again. Roll this release
out as **Procedure A** (§6), with the re-registration it requires.

The base is now `1.1`: photos are shrunk to a 2048 px longest side before
detection (`_MAX_DETECTION_SIDE` in `indexer/inference.py`), so a 12 MP photo
does not reach dlib's CNN upsampled to ~48 MP. Rows therefore record
from `"1.1"` to `"1.1+det=hog+jit=1"`, and production, which runs
`FACE_DETECTION_MODEL=cnn`, records `1.1+det=cnn+jit=1`. The service was never
deployed under `1.0`, so no stored row changes identity.

## 2. What "the identity" is

A stored row records what produced its vector:

| Column | Meaning |
| --- | --- |
| `model_name` | the encoder, e.g. `dlib_face_recognition_resnet_model_v1` |
| `model_version` | the version of that encoder's weights |
| `preprocessing_version` | everything upstream of the encoder that moves the vector: detection, alignment, jittering, decoding, colour order. Recorded as the configured base plus the two encoding knobs — `1.0+det=hog+jit=1` — derived rather than typed (§4) |
| `embedding` | `vector(128)` — the width is part of the identity too |

`nearest_users` (`database/repositories.py`) filters on all three strings, so a
vector is never ranked against one a different pipeline produced, and
`upsert_embedding` writes the triple on every registration, so it always
describes the vector actually stored. `api/signup.py` and `indexer/matching.py`
are the two callers, and they read the same three settings —
`tests/unit/test_vector_compatibility.py` is what holds them to it.

**The width is not configurable.** It is stated once in the code — `EMBEDDING_DIM`
in `indexer/inference.py` and in `database/models.py` — and once per vector column
in the schema: `migrations/versions/001_initial.py` builds
`user_face_embeddings.embedding` with `ck_embedding_dim`, and
`migrations/versions/002_event_faces.py` builds `event_faces.embedding` with
`ck_event_faces_embedding_dim`. A width change is a code change plus a revision
that moves both columns, never an environment variable.

## 3. What the service already does for you

* Both vector columns and their CHECK constraints refuse any vector that is not
  128 wide.
* Both write paths validate the vector against that same width before it is
  compared or stored, and refuse it under the code `invalid_embedding`: the
  registration flow before it writes, the event pipeline before it matches. A
  vector the column cannot hold therefore never reaches PostgreSQL, and the
  refusal is not a `persistence_failed` — the 500 that sends an operator to the
  database looking for a storage problem rather than at the model.
* The version recorded on a row is **derived from the base and the two knobs**,
  in one place (`Config.recorded_preprocessing_version`), and both the
  registration write and the matching query read that one value. Changing the
  detection model or the jitter count therefore changes the identity by itself
  (§4) instead of relying on an operator to remember.
* Matching never compares across identities: rows whose triple differs from the
  deployed one are not candidates at all.
* If the table holds embeddings but none for the deployed triple, the query
  raises `IncompatibleVectorError`. The consumer classifies that as **permanent**
  with the code `incompatible_vector`: a terminal `failed` result is published to
  Events, the job is marked failed, and the SQS message is **deleted**. Nothing
  is retried, and nothing is recoverable later.
* A user has exactly one row, replaced wholesale on re-registration.

## 4. What the identity covers, and what it does not

* **Two knobs move the embedding space, and they are inside the recorded
  identity.** The detector decides which pixels are cropped and the jitter count
  decides how the encoder averages its answer, so both change the vector for the
  same face:

  | Setting | Why it moves the vectors |
  | --- | --- |
  | `FACE_DETECTION_MODEL` (`hog` → `cnn`) | different boxes → different crops → different encodings |
  | `NUM_JITTERS` | the encoder averages that many jittered passes; a different count is a different vector for the same face |

  Neither is left for an operator to remember. The preprocessing version a row
  records is **derived from the base and the two knobs** — with the defaults,
  `1.0+det=hog+jit=1` — and both record sites read that one value, so changing
  either knob changes the identity by itself: the old rows stop being candidates
  and the new ones are recorded under a name that says which pipeline produced
  them. Re-registration is still required; the derivation moves the boundary, it
  does not convert a vector.
* **Three things move the embedding space and have no knob behind them:** the
  alignment model in `indexer/inference.py` (`_ENCODING_MODEL`), the decode, and
  the colour order. A change in any of them is expressed by hand, by bumping
  `FACE_PREPROCESSING_VERSION` — the base that the recorded value is composed
  onto. This is the half the derivation deliberately does not take over: it
  cannot see a code change, and the base is the only place to say one happened.
* **The triple is a claim, not a measurement.** Nothing verifies that the weights
  loaded in the process are the ones the triple names. If you set
  `FACE_MODEL_VERSION=2.0` while running the 1.0 weights, every check in the
  service passes and every comparison is meaningless.
* **Configured per process.** The process serving `/faces/register` and the
  worker consuming event jobs read their settings independently. Rolling one
  without the other produces the same corruption from the other direction — new
  vectors written under an old identity, or the old identity queried against new
  rows. There is no dual-identity mode and no cross-process check.

## 5. Decide: does your change move the embedding space?

| Change | What happens to the identity | Stored vectors still valid? |
| --- | --- | --- |
| A different encoder (dlib → ArcFace) | `FACE_MODEL_NAME` (+ `FACE_MODEL_VERSION`) must be set | no — re-registration required |
| New weights of the same encoder | `FACE_MODEL_VERSION` must be set | no — re-registration required |
| Detection model `hog` → `cnn` | automatic: the recorded version gains `det=cnn` | no — re-registration required |
| `NUM_JITTERS` change | automatic: the recorded version gains the new `jit=` | no — re-registration required |
| Alignment model, decode or colour order change | by hand: bump `FACE_PREPROCESSING_VERSION` (the base) | no — re-registration required |
| Embedding width 128 → N | identity change **and** code **and** a new revision (§7) | no — re-registration required |
| `MATCH_MAX_DISTANCE`, `MATCH_NEIGHBOURS` | none | yes — these decide who is *reported*, not what a vector means |
| Worker concurrency, queues, storage, auth, image size caps | none | yes |

"Automatic" in that table means the record moves without anyone remembering; it
does **not** mean the old vectors become usable. Every row written by the previous
pipeline is from another identity and has to be registered again.

If the answer is "yes it moves" or "I am not sure", treat it as moving. The cost
of a needless version bump is a re-registration round; the cost of a missed one
is wrong matches.

## 6. Procedure A — a change that moves the space, at the same width

1. **Bump the identity.** Set the model settings for the new model in the
   configuration of every process (`FACE_MODEL_NAME`, `FACE_MODEL_VERSION`), and
   `FACE_PREPROCESSING_VERSION` only for a move that has no knob behind it (§4).
   The detection model and jitter count need no bump: the recorded version
   derives from them, so changing them in the same release is the bump. Change no
   code.
2. **Deploy all processes together.** Registration and matching move in the same
   release; a half-rolled release is worse than either state alone.
3. **Expect a failure window.** Two phases, and they behave differently:
   * **While no row carries the new triple** — every job that finds at least one
     face raises `IncompatibleVectorError`: a terminal `failed` result with code
     `incompatible_vector`, and the message is deleted. Nothing retries, so those
     photos are simply not matched. The burst is expected; see §9 before
     assuming the worst.
   * **From the first re-registration onward** — jobs complete again. A user who
     has not re-registered yet does **not** match: their photo is processed and
     reported as "no matches". This phase is silent, and it lasts until that user
     re-registers. Results carry no identity, so Events cannot tell "no match"
     from "not re-registered yet" — drive re-registration from the product side
     as part of the upgrade.
4. **Verify** (§10).
5. **Roll back only by reverting both halves** — the model *and* the triple. A
   triple revert alone hides the rows written under the new identity and leaves
   the process running the new model, which is the corruption case: new vectors
   written under the old identity. Either way, registrations made during the
   window have to be repeated.

## 7. Procedure B — a change of the embedding width

The width is written in two code files and in both vector columns of the schema,
and a width change is the upgrade that most easily half-lands:

1. `indexer/inference.py: EMBEDDING_DIM` and `database/models.py: EMBEDDING_DIM`
   change together. They are the width the engine produces and the width both
   write paths validate against; `tests/unit/test_vector_compatibility.py` fails
   if they disagree, and if either disagrees with the engine's default.
2. Add a **new** alembic revision. Do not edit `001_initial` or
   `002_event_faces`: they are frozen snapshots, and they say so. Both tables
   hold a vector column, so the new revision moves **both**: it alters
   `embedding` to the new width in `user_face_embeddings` and in `event_faces`,
   replaces each table's CHECK (`ck_embedding_dim` and
   `ck_event_faces_embedding_dim`), and rebuilds both HNSW indexes
   (`ix_user_face_embeddings_hnsw`, `ix_event_faces_hnsw`) — an HNSW index is
   built for one vector type, so it does not survive a column type change.
   Moving one table and not the other leaves the registration path writing
   vectors the stored event faces cannot be compared against, which surfaces as
   a dimension error rather than as the half-landed migration it is.
3. Bump the identity as well. A width change is by definition a different vector
   space, so all of Procedure A applies — including re-registration.
4. Follow Procedure A's deploy, window and verification steps.

## 8. Existing users: re-embedding, and why nothing does it for you

**Yes, every existing user must be re-embedded** whenever the space moves — and
in this service that means **they must register again**.

* There is nothing to convert *with*. A stored embedding is a point produced by
  one encoder; mapping it into another encoder's space is a learned projection
  this service does not have and cannot train.
* There is nothing to convert *from*. The service stores no photograph: the
  registration row holds the vector only, and event photos are decoded, matched
  and dropped on the way through. There is no archive to run a batch job over,
  so a re-embedding job would have no input even if one existed.
* Re-embedding is therefore the existing flow: the user uploads a photo to
  `POST /faces/register`, which replaces their one row and answers with the
  identity of the vector now stored. A client can compare that triple with the
  deployment's to know whether it needs to ask the user again.

> **No automatic re-embedding pipeline is built here.** There is no flag on the
> row, no queue message, no scheduled job and no "needs re-registration" marker.
> Nothing in this service tells a user that they must register again, and nothing
> keeps a photo for the day they do. Re-registration is a product-side action,
> and it is the only path back to being matchable.

## 9. The filtered index: matches can go missing during the window (measured)

pgvector applies the identity `WHERE` **after** the HNSW index scan. The scan
returns its nearest candidates without regard to identity, and rows of the other
identity are discarded afterwards, so during a mixed window the query can return
fewer rows than `k` — or none at all — even though matching rows exist.

Measured on this deployment's image (`pgvector/pgvector:pg16`, pgvector 0.8.7,
PostgreSQL 16.15, default `hnsw.iterative_scan = off`), in a temporary table of
20 000 rows of one identity close to the probe and 20 000 of another far from it:

```sql
SELECT id FROM probe WHERE identity = 'new' ORDER BY embedding <=> '[1,0]' LIMIT 5;
-- 0 rows, while 20 000 rows carry identity 'new'
-- with `SET hnsw.iterative_scan = strict_order`, the same query returns 5
```

Two consequences, both confined to the window where the table holds two
identities:

1. **A match can be missed.** A user who has re-registered can fail to match a
   photo the table would have matched under a full scan.
2. **`incompatible_vector` can be raised for a compatible table.** If the scan
   surfaces none of the deployed identity's rows, `nearest_users` sees an empty
   result against a populated table — its definition of "the stored vectors are
   incompatible" — and fails the job permanently. A burst of those during the
   window does not by itself mean the upgrade went wrong.

The mitigation that exists is `hnsw.iterative_scan` (0.8.0+), set on the session
the match runs in. For **`nearest_users`** — the forward matcher — it is still
**not** enabled: the setting was deliberately deferred there rather than shipped
unmeasured. It is not that the case cannot be exercised — a temporary table of
40 000 rows with an HNSW index over it is a ~20-second integration fixture that
does not touch `user_face_embeddings` at all (that is how the measurement above
was taken) — it is that no such fixture is built and the setting is not shipped
for that reader. The procedural mitigation is to keep the window short: one
deploy, then re-register users promptly.

**The retroactive scan is the second reader of the same index**, through the probe
over `event_faces` that `nearest_event_faces` builds, and `indexer/retroactive.py`
stops when that probe returns fewer rows than the window it asked for, on the
reading that the table has no more rows to give. That reading is false for
exactly the reason this section is about: the walk returns its nearest candidates
without regard to identity, the filter discards them afterwards, and during a
mixed window the probe can come back short with matching rows still outside it —
so a scan for a user whose photographs span the boundary returns an incomplete
set. The scan does now warn when it stops on a short window whose farthest row is
still inside its tolerance, which is this defect's shape whenever some of the
wanted identity's rows *were* reached; what stays silent is the case measured
here, where every row the walk surfaced was discarded and the probe came back
with nothing to compare. There is a second and unrelated way the window comes
back short, measured and recorded in `docs/retroactive-matching.md` §2:
pgvector's HNSW walk returns at most `hnsw.ef_search` rows whatever the `LIMIT`
says, and that default is 40; a third is the walk's own resource budget, which
stops it short of a window it could have filled (`retroactive-matching.md` §5).
`nearest_event_faces` therefore sets `hnsw.ef_search` to the window it was asked
for, `hnsw.iterative_scan = strict_order`, `hnsw.max_scan_tuples` to the window
and `hnsw.scan_mem_multiplier` to its maximum, all transaction-locally.
**Whoever changes that probe must keep all four settings**: the scan's own exit
condition depends on them, and `tests/integration/test_retroactive.py` holds them
— its two index-path scenarios force the sequential scan off, and the second asks
for a window wider than `ef_search`'s own maximum, so that removing
`iterative_scan` alone fails it rather than passing alongside `ef_search`. What
none of that removes is this section's hazard: the budget is finite, so a table
holding *more* foreign candidates than the walk may visit still comes back short.

### The window closes in one table and not in the other

Everything above treats the mixed state as temporary. For
`user_face_embeddings` it is: a re-registration replaces that user's one row —
`upsert_embedding`'s `ON CONFLICT DO UPDATE`, the identity columns included — so
a re-registration campaign drains the table of the previous identity, and the
window closes with the last user who registers again. **`event_faces` has no
equivalent step, so its half of the window does not close at all.** A stored
event face is rewritten by exactly one thing — `replace_event_faces`, called
from the event-photo pipeline as it processes a photograph — and that runs only
while that photograph's job is being processed. Nothing here reprocesses one:
there is no rerun route and no sweep, and the row keeps `event_id`, `photo_id`,
its vector and the triple but no bucket and no object key, so this service
cannot even assemble the job message that would fetch the photograph again
(`JobMessage` carries both, `schemas/messages.py`). A redelivered message does
not do it either: the ledger's row for the key is terminal, and a terminal row
for the same photograph is acknowledged and deleted without running anything.

**So the older triple stays in `event_faces` for good, and those rows are out of
every scan that follows.** The scan narrows on the deployed triple, so a
photograph whose faces were stored before the bump is not a candidate for any
user who registers afterwards — until someone sends its job again, which is
Events' action and not this service's, and under a key the ledger does not
already hold terminal, or the consumer reads the delivery as a redelivery of the
job it already ran and deletes it. For photographs belonging to events that are
over and forgotten, that may never happen.

**An operator should decide this rather than assume it away.** Either arrange
the reprocessing with Events — each affected photograph's job sent again under a
fresh key — or accept that events photographed before the upgrade are outside
the retroactive scan from then on, and say so on the product side: a user who
registers afterwards is shown nothing from them, and no answer says why. The
stale rows are inert either way, since no query the deployment runs can reach
them, and the README's Limitations already record that they are kept for ever.
Two things are worth weighing before deleting them, which is the other way to
close this out: a rollback (§6, step 5) is what would make them live again, and
until then they are biometric data that nothing here uses.

## 10. Verification

Through `psql`, before and after the rollout:

```sql
-- Which identities do the two tables hold, and at which width? Each row comes
-- with its count, and what is expected is the deployed triple — the
-- preprocessing version as the derived string, e.g. 1.0+det=hog+jit=1 — at the
-- *same* width in both tables, 128 or the new one. Two answers are not faults:
-- event_faces reports no row at all when no event photo has been processed yet,
-- and it holds a row for the *older* triple until the photographs written under
-- it are processed again — which, as §9's last note says, is not a window: a
-- re-registration drains the older triple out of user_face_embeddings, and
-- nothing drains it out of event_faces. A second row there is expected however
-- long ago the upgrade happened, and what it means is that the events
-- photographed before it are outside the retroactive scan rather than that the
-- deploy half-landed. What is a fault is a width that differs between the
-- tables, or a triple no release ever shipped — the half-landed migration §7
-- warns about, invisible in the other table's answer.
SELECT model_name, model_version, preprocessing_version,
       vector_dims(embedding) AS width, count(*)
FROM user_face_embeddings
GROUP BY 1, 2, 3, 4;

SELECT model_name, model_version, preprocessing_version,
       vector_dims(embedding) AS width, count(*)
FROM event_faces
GROUP BY 1, 2, 3, 4;
```

```sql
-- Both columns and their constraints, as the database has them.
\d user_face_embeddings
\d event_faces
```

```sql
-- §9's window, seen from the retroactive scan's probe: a window of 1000 on a
-- table big enough for the HNSW index must come back full, not forty rows.
-- pgvector returns at most `hnsw.ef_search` rows whatever the LIMIT says, and
-- the scan reads a short window as an exhausted table — so 40 rows here means
-- the probe is not setting the walk's budget and a late registration will be
-- shown forty photographs with no warning at all. `<vector>` is any registered
-- user's embedding, e.g. via
--   SELECT embedding FROM user_face_embeddings LIMIT 1;
BEGIN;
SET LOCAL hnsw.ef_search = 1000;
SET LOCAL hnsw.iterative_scan = strict_order;
SELECT count(*) FROM (
    SELECT id FROM event_faces ORDER BY embedding <=> '<vector>'::vector LIMIT 1000
) AS window;
COMMIT;
-- Expect the number of rows in event_faces, or 1000, whichever is smaller.
```

Then, end to end: register a test user through `POST /faces/register` and check
the response's triple is the deployed one, and publish one event job whose photo
contains that user's face and read the result back off the results queue. A
`completed` result with the right user in `matches` is the only evidence that
the two paths agree; a `failed` result with `error = "incompatible_vector"` means
they do not (§9 explains the one exception to that reading).

## 11. If you suspect matches are already wrong

Symptoms: matches against people who are not in the photo, distances that look
ordinary, no errors in the logs, and every stored row carrying the deployed
triple.

The triple will not tell you what went wrong — if it had, the check would have
caught it. What the recorded value does cover is the two encoding knobs (§4), so
the remaining causes are the ones it cannot see: a release that rolled the
registration process and the worker at different times, weights replaced under a
`FACE_MODEL_VERSION` that did not move, or a change with no knob behind it — the
decode, the colour order, the alignment model — made without bumping
`FACE_PREPROCESSING_VERSION`. Look at the configuration history of *both*
processes and at what the release changed in code.

The remedy is not a repair: the stored vectors cannot be corrected. Bump the
identity so the damaged rows are excluded from matching, then have users register
again.
