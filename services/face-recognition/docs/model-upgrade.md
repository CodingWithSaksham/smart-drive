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

## 2. What "the identity" is

A stored row records what produced its vector:

| Column | Meaning |
| --- | --- |
| `model_name` | the encoder, e.g. `dlib_face_recognition_resnet_model_v1` |
| `model_version` | the version of that encoder's weights |
| `preprocessing_version` | everything upstream of the encoder that moves the vector: detection, alignment, jittering, decoding, colour order |
| `embedding` | `vector(128)` — the width is part of the identity too |

`nearest_users` (`database/repositories.py`) filters on all three strings, so a
vector is never ranked against one a different pipeline produced, and
`upsert_embedding` writes the triple on every registration, so it always
describes the vector actually stored. `api/signup.py` and `indexer/matching.py`
are the two callers, and they read the same three settings —
`tests/unit/test_vector_compatibility.py` is what holds them to it.

**The width is not configurable.** It is stated once in the code — `EMBEDDING_DIM`
in `indexer/inference.py` and in `database/models.py` — and once in the schema
(`migrations/versions/001_initial.py`, column type and `ck_embedding_dim`). A
width change is a code change plus a revision, never an environment variable.

## 3. What the service already does for you

* The column and its CHECK constraint refuse any vector that is not 128 wide.
* Both write paths validate the vector against that same width before it is
  compared or stored, and refuse it under the code `invalid_embedding`: the
  registration flow before it writes, the event pipeline before it matches. A
  vector the column cannot hold therefore never reaches PostgreSQL, and the
  refusal is not a `persistence_failed` — the 500 that sends an operator to the
  database looking for a storage problem rather than at the model.
* Matching never compares across identities: rows whose triple differs from the
  deployed one are not candidates at all.
* If the table holds embeddings but none for the deployed triple, the query
  raises `IncompatibleVectorError`. The consumer classifies that as **permanent**
  with the code `incompatible_vector`: a terminal `failed` result is published to
  Events, the job is marked failed, and the SQS message is **deleted**. Nothing
  is retried, and nothing is recoverable later.
* A user has exactly one row, replaced wholesale on re-registration.

## 4. What nothing checks for you

* **The triple is a claim, not a measurement.** Nothing verifies that the weights
  loaded in the process are the ones the triple names. If you set
  `FACE_MODEL_VERSION=2.0` while running the 1.0 weights, every check in the
  service passes and every comparison is meaningless.
* **Three knobs move the embedding space and are not part of the triple:**

  | Setting | Why it moves the vectors |
  | --- | --- |
  | `FACE_DETECTION_MODEL` (`hog` → `cnn`) | different boxes → different crops → different encodings |
  | `NUM_JITTERS` | the encoder averages that many jittered passes; a different count is a different vector for the same face |
  | `_ENCODING_MODEL` (code constant, `small`) | the 5-point alignment landmark model decides where the crop lands |

  Changing any of them **requires** bumping `FACE_PREPROCESSING_VERSION` by hand.
  The service will not notice if you don't: the vectors change, the triple does
  not, and stored and freshly produced vectors are compared as if comparable.
  This is the corruption case, and it is silent by construction.
* **Configured per process.** The process serving `/faces/register` and the
  worker consuming event jobs read their settings independently. Rolling one
  without the other produces the same corruption from the other direction — new
  vectors written under an old identity, or the old identity queried against new
  rows. There is no dual-identity mode and no cross-process check.

## 5. Decide: does your change move the embedding space?

| Change | Identity to bump | Stored vectors still valid? |
| --- | --- | --- |
| A different encoder (dlib → ArcFace) | `model_name` (+ `model_version`) | no — re-registration required |
| New weights of the same encoder | `model_version` | no — re-registration required |
| Detection model `hog` → `cnn` | `preprocessing_version` | no — re-registration required |
| `NUM_JITTERS` change | `preprocessing_version` | no — re-registration required |
| Alignment model, decode or colour order change | `preprocessing_version` | no — re-registration required |
| Embedding width 128 → N | identity bump **and** code **and** a new revision (§6) | no — re-registration required |
| `MATCH_MAX_DISTANCE`, `MATCH_NEIGHBOURS` | none | yes — these decide who is *reported*, not what a vector means |
| Worker concurrency, queues, storage, auth, image size caps | none | yes |

If the answer is "yes it moves" or "I am not sure", treat it as moving. The cost
of a needless version bump is a re-registration round; the cost of a missed one
is wrong matches.

## 6. Procedure A — a change that moves the space, at the same width

1. **Bump the identity.** Set the three settings for the new model in the
   configuration of every process (`FACE_MODEL_VERSION`, and
   `FACE_PREPROCESSING_VERSION` for any preprocessing move). Change no code.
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

The width is written in two code files and one revision, and a width change is
the upgrade that most easily half-lands:

1. `indexer/inference.py: EMBEDDING_DIM` and `database/models.py: EMBEDDING_DIM`
   change together. They are the width the engine produces and the width both
   write paths validate against; `tests/unit/test_vector_compatibility.py` fails
   if they disagree, and if either disagrees with the engine's default.
2. Add a **new** alembic revision. Do not edit `001_initial`: it is a frozen
   snapshot, and it says so. The new revision alters `embedding` to the new
   width, replaces `ck_embedding_dim`, and rebuilds `ix_user_face_embeddings_hnsw`
   — an HNSW index is built for one vector type, so it does not survive a column
   type change.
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
the match runs in. It is **not** enabled here: it is a setting whose effect this
service's tests cannot exercise without a mixed table, and it was deferred
deliberately rather than shipped unmeasured. The procedural mitigation is to keep
the window short: one deploy, then re-register users promptly.

## 10. Verification

Through `psql`, before and after the rollout:

```sql
-- Which identities does the index actually hold, and at what width?
-- Expect one row: the deployed triple, and 128 (or the new width).
SELECT model_name, model_version, preprocessing_version,
       vector_dims(embedding) AS width, count(*)
FROM user_face_embeddings
GROUP BY 1, 2, 3, 4;
```

```sql
-- The column and its constraint, as the database has them.
\d user_face_embeddings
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
caught it. Look instead at the configuration history of *both* processes: a
`NUM_JITTERS` or `FACE_DETECTION_MODEL` change without a
`FACE_PREPROCESSING_VERSION` bump, or a release that rolled the registration
process and the worker at different times, produces exactly this.

The remedy is not a repair: the stored vectors cannot be corrected. Bump the
identity so the damaged rows are excluded from matching, then have users register
again.
