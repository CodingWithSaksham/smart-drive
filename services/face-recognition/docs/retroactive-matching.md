# Retroactive event-photo matching

Read this before adding a table of event faces, a scan, or anything that tries to
make a late registration cheap.

People register *after* an event. They open the app because a link arrived and they
want their photographs; they do not sign up weeks in advance. Without retroactive
matching they see only the events that happened since they registered — which is the
wrong half of the product, and the half nobody would use.

---

Everything below follows from one sentence:

> A user is shown an event when a row in Events' `photo_faces` table links them to one
> of its photos, so a late registration must produce those rows for photographs the
> service has already processed and forgotten.

## 1. What the service does today, and what it would have to remember

The worker decodes a photo, detects every face, embeds each one, writes those vectors
to `event_faces`, asks the index which registered users they resemble, publishes the
matches and drops everything else — the photograph, the crop and the encoding it was
built from. Nothing about a person who has not registered survives the job *except
those vectors*.

**That one exception is the whole design.** Without it, the evidence needed to match
a user later would be destroyed at the moment it is produced: the job holds the only
copy and the job ends. The README's "What is never kept, in any sink — and the one
thing that is kept" says exactly this, and the retention question §6 leaves open is
about that one row rather than about the photograph. With it, a registration that
arrives late has two ways to find old photographs, and they differ in what they cost:

| | Re-run the album's jobs | Store the faces, scan them |
|---|---|---|
| Work per registration | every photo in the album: fetch, decode, detect, embed | one query |
| Total | O(photos × batch windows) | O(photos) at ingest, then O(users) |
| Storage | none | one 128-d vector per face |

**The second column wins on the only axis that grows.** A 5,000-photo album is
15–40 GB of object-storage egress per pass, and passes multiply with every batch
window in which somebody registers. At the ~3 TB of images this deployment expects,
re-running is not a slower version of the right answer — it is a different order of
magnitude, repeated.

The storage objection does not survive arithmetic. A `float32` 128-d vector is 512
bytes; a million photographs at two faces each is about 2M vectors, roughly 1 GB, or
2–4 GB with an index over them. **The trade is not storage against speed. It is a
retention decision (§6) against bandwidth.**

**Store every detected face, not only the unmatched ones.** Skipping a face because
it already matched user A at ingest makes it permanently invisible to a later
registrant B who also matches it, and nothing recovers it afterwards. The downstream
table already permits several users per photograph — `photo_faces` is unique on
`(PhotoID, UserID)`, not on `PhotoID` — so nothing needs to change for this. The cost
is roughly double the rows, which is bytes against terabytes.

## 2. The scan: indexed, with a cap that grows

The scan answers one question — which stored faces resemble this new user — and its
shape is decided by a limitation worth stating plainly:

**pgvector's HNSW index serves top-`k` queries only. There is no indexed "give me
everything within distance *d*".** Measured on this deployment's image
(`pgvector/pgvector:0.8.7-pg18`, 20,000 rows of `vector(128)`):

```sql
-- Plans as Seq Scan, 5.175 ms. The index is not used, and no setting changes that.
SELECT id FROM probe WHERE embedding <=> (SELECT embedding FROM q) <= 0.078;

-- Plans as Index Scan. 0.400 ms at k = 5.
SELECT id FROM probe ORDER BY embedding <=> (SELECT embedding FROM q) LIMIT 5;
```

A range predicate stays a sequential scan with `hnsw.iterative_scan` set to either
`off` or `relaxed_order` — that setting continues a *top-`k`* walk and does not make a
range predicate indexable. So an indexed scan has to be written as top-`k`, and the
only way to make that complete is to let `k` grow:

```
k = 1000
loop:
    rows = SELECT event_id, photo_id, embedding <=> :query AS distance
           FROM event_faces
           WHERE <identity triple>
           ORDER BY distance
           LIMIT k
    keep the rows whose distance is within the tolerance
    if fewer than k rows came back:          stop   -- the table is exhausted
                                                     -- and warn if the farthest
                                                     -- row in hand is still a
                                                     -- match (§5 explains why)
    if the k-th distance is past tolerance:  stop   -- everything inside is in hand
    k *= 4
```

**The `k = 1000` timing this note first recorded was measuring 40 rows.** pgvector's
HNSW walk fills a candidate queue of `hnsw.ef_search` rows and returns **at most that
many, whatever the `LIMIT` says**; the default is 40. Re-measured on this deployment's
image, 1,000 distinct rows with the sequential scan disabled: `LIMIT 1000` returns
**40 rows** at the defaults, and 1,000 with `SET hnsw.ef_search = 1000`. So "0.410 ms
at `LIMIT 1000`" was the cost of a forty-row answer, and §5's `ef_search = 40` is why.
**No measurement of an index-path answer is meaningful unless the `ef_search` that
produced it is stated**, and every window a caller asks for needs the walk raised to
it: `nearest_event_faces` sets, transaction-locally, `hnsw.ef_search` to the window it
was asked for (clamped to pgvector's 1..1000) and `hnsw.iterative_scan =
strict_order`, which is what lets a window wider than 1000 keep filling. Without them
a window of 1,000 returns 40 rows, and the loop above reads that short window as "the
table is exhausted" — the silent truncation this whole note is about.

**The `LIMIT` grows; it is never a result cap, and this is the one rule that
matters.** A fixed `LIMIT` is not "some false negatives" — it is *systematic*
truncation. Rows arrive sorted by distance, so what gets cut correlates with event,
lighting and camera, and a user can lose every photograph from one event while the
result still reads as a complete success. A growing cap degrades to approximation
instead, and approximation is the failure a product can accept.

A typical user resolves in **one indexed query**: a handful of matches inside a
`k = 1000` window means the k-th distance is already past the tolerance, so the loop
exits immediately. Only a user who appears in tens of thousands of photographs grows
`k` towards the size of the table — and for them a scan is the right answer anyway,
so the cost curve bends the right way.

**One `LIMIT` that can never bind does not work**, and it is worth recording because
it is the first thing anyone proposes. Setting `LIMIT` to the maximum `bigint` does
not produce an indexed full enumeration: the planner sees a limit larger than the
table, concludes the index prunes nothing when every row must come back, and plans a
**Seq Scan + Sort**. Measured on the same table, **9.679 ms** for
`LIMIT 9223372036854775807` against **7.433 ms** for the bare range predicate. It is
the worst of the options — no index, and a sort of the whole table on top of the scan.
**Both figures are full-table scans and neither is a row count**, which is what §8
now says about them: the `LIMIT` form returns every row the table holds and the range
predicate only the rows inside its tolerance, so the difference between the two
figures is the sort and not a per-row rate. Re-measured for §8 on a fresh 20,000-row
fixture, the same shape: a **Seq Scan + Sort** returning all 20,000 rows at 14.683 ms,
against 6.177 ms for the range predicate. Pruning happens only when the limit is small
enough to make most of the table irrelevant.

## 3. The scan is unscoped by event, and that is a choice

Nothing in the query mentions `event_id`. That is a product decision rather than a
constraint: the caller wants every event at once and groups the result downstream, so
there is no reason to ask the database for one album at a time. It also means no
result is allocated between events — every face inside the tolerance is reported,
whether it belongs to the event the user was thinking of or one they had forgotten.

`event_id` is denormalised onto the stored rows so that grouping, and deletion, need
no join.

## 4. The tolerance is the only bound, and it is unmeasured here

Under §2 the tolerance decides the size of the answer. It is the same *kind* of number
as `MATCH_MAX_DISTANCE` and it is **not** the same number: the reverse direction
compares one face against every face the service has ever stored, so the number of
comparisons — and with it the expected number of false accepts — scales with the size
of the table rather than with the size of one gallery.

What the repository knows about the forward direction, with the caveat attached to
each figure:

- `config.py:121` — unrelated unit vectors start at cosine **0.75**.
- `tests/unit/test_config.py:33,39` — the measured impostor floor is **0.108**, over a
  0.108–0.153 range across 30 boxes. This is the bar the shipped placeholder `0.078`
  sits under, and it is what makes `0.078` defensible in the forward direction.
- That `0.108` is **30 background patches of a single photograph**, not a population.
  It is a floor established on one image, and extrapolating it to "no false accepts
  across millions of comparisons" is not supported by the measurement that produced it.

So the reverse direction needs its own calibration and there is no corpus to take it
from. Until there is, this is the number that decides both the false accepts a user
sees and the photographs they never learn about — and unlike an approximate index, it
fails the same way for everybody.

## 5. The identity triple is a filter, and what `hnsw.iterative_scan` is for

The query in §2 carries `WHERE model_name = … AND model_version = …
AND preprocessing_version = …`. It has to: a vector is only comparable with another
vector from the same pipeline, which is the entire subject of `docs/model-upgrade.md`.

**pgvector applies that `WHERE` after the HNSW walk**, so the walk can return rows the
filter then discards. `docs/model-upgrade.md` §9 measures the consequence — a filtered
query returning **0 rows** against a table holding 20,000 matching ones. Today the
triple matches every stored row, so nothing is discarded and there is no problem.
**The first model upgrade makes it selective, and the defect arrives mid-upgrade
against a live index.**

The mitigation is `hnsw.iterative_scan`, which continues the walk until `k` rows
survive the filter. It is present in this build — `ef_search = 40`,
`iterative_scan = off`, `max_scan_tuples = 20000`, `scan_mem_multiplier = 1` are the
defaults — and it is **not** a fix for §2's range-predicate question, which was
measured and which no setting helps.

**Enabling it is no longer deferred: `nearest_event_faces` sets it, in
`strict_order`, on the transaction its probe runs in.** §5's original reasoning —
that the post-filter only becomes selective after the first model upgrade, so nothing
needs it today — was incomplete, and §2 is where it fails: `iterative_scan` also
governs whether a window of `k` can be **filled at all**. With the defaults, a
`LIMIT 1000` returns 40 rows, so a caller that reads a short window as an exhausted
table would return forty photographs and call the answer complete. The probe
therefore sets, transaction-locally:

* `hnsw.ef_search` to the window it was asked for, clamped to pgvector's `1..1000`,
  because the setting is validated and errors outside that range;
* `hnsw.iterative_scan = strict_order`, so a window wider than 1000 keeps filling —
  and fills **in distance order**, which the scan's exit condition reads
  (`rows[-1]` is only the farthest row of the window if the window is ordered).
  `relaxed_order` would be faster and is wrong here for exactly that reason;
* `hnsw.max_scan_tuples` to the window, never below pgvector's own 20,000 default;
  and
* `hnsw.scan_mem_multiplier` to its maximum, so that the memory half of the walk's
  budget cannot stop it below the tuple half.

**The walk has two more budgets, and they stop it short of the window rather than at
the window's size.** An iterative scan ends when it has visited
`hnsw.max_scan_tuples` tuples *or* when the memory it retains passes `work_mem` times
`hnsw.scan_mem_multiplier`; either one hands the caller fewer rows than it asked for,
which is the same short window §2 is about. This was measured twice and the first
reading of it was wrong. A 25,000-row window on a 30,000-row table returned **20,214**
rows with the defaults and **25,000** — every row — once `max_scan_tuples` was raised:
the tuple cap was the stop. A 64,000-row window on a 120,000-row table returned
**24,118** rows even with `max_scan_tuples` at 500,000, and **64,000** once the memory
budget was raised too: there the memory cap was the stop. What the note recorded as
"raising `max_scan_tuples` changed nothing, so the walk ran out of candidates" was a
single measurement in which the *other* half of the budget was the binding one, and
the inference drawn from it — that the setting is irrelevant — was false.

The hazard §9 describes is therefore live for `nearest_users`, which does **not** set
any of this, and reduced for this probe, whose walk is given the budget its window
implies; see `docs/model-upgrade.md` §9, which is written for the upgrade window and
names both.

## 6. Open inputs

These are decisions this note does not make. Each is stated with the cost of getting
it wrong, because each is easy to defer and expensive to defer badly.

- **Retention.** How long are event faces kept, and what happens when that period
  lapses — are they deleted, and does a late registration then fail silently or say
  so? Storing a face vector means storing biometric data about somebody who has not
  registered with this service, and an unbounded period is the version of that which
  is hardest to defend.
- **Consent basis.** GDPR and BIPA do not reach a service operated in India only. The
  governing regime is the DPDP Act 2023, which has not been researched for this design
  and should be before the table exists. Nothing here should be read as having
  answered it.
- **Deletion.** What removes a stored face — the event being deleted, an account
  closing, or a person asking not to be matchable. Events cascades its own
  `photo_faces` rows; nothing cascades into this service's table.
- **The reverse tolerance**, per §4.

## 7. Why not a dedicated vector database

Because the numbers do not ask for one, and the service boundary argues against it.

The vector corpus is **1–4 GB against ~3 TB of images**. The scan runs once per
registration rather than once per request, and for a typical user it is a single
indexed query. A second datastore would buy nothing on either axis, and it would cost
the thing this service's correctness rests on: the embeddings would leave the
transaction that keeps them consistent with the identity triple they were produced
under — which is the consistency `docs/model-upgrade.md` exists to protect.

Revisit past roughly ten to fifty million vectors, or if the scan ever moves onto a
request path. Neither is true today.

## 8. How these numbers were taken

Three fixtures, each in a throwaway table in the tmpfs-backed test container, none of
them touching a production table. All against `pgvector/pgvector:0.8.7-pg18`, which
the compose files pin: **0.8 is the floor this design needs** — `hnsw.iterative_scan`
arrived in pgvector 0.8.0, and against an older server the `set_config` calls in
`nearest_event_faces` raise nothing, because an unknown dotted setting is accepted as
a placeholder — so a build without it would answer §5's question by truncating
silently rather than by failing.

- **Post-filtering.** Two events in one table: 20,000 rows of `vector(3)` at cosine
  ≈ 0.138 from the probe, and 20,000 at ≈ 0.0001. The query filtered to the *farther*
  event returned **0 rows** of a requested 5; the same query with
  `hnsw.iterative_scan = relaxed_order` returned 5; unfiltered it returned 5.
  Reproducing this needs the filtered group to be the farther one — putting it nearest
  the probe returns 5 of 5 and hides the defect entirely.
- **Plan.** 20,000 rows of `vector(128)` with an HNSW index. `EXPLAIN (COSTS OFF)`
  shows the range predicate as a **Seq Scan** and `ORDER BY … LIMIT` as an
  **Index Scan**, with the range predicate unchanged by `iterative_scan`.
- **Timing.** The same table under `EXPLAIN (ANALYZE)`: 5.175 ms for the range
  predicate at a 0.078 tolerance and 7.433 ms at 0.9; 0.400 ms for `LIMIT 5`; 0.410 ms
  for `LIMIT 1000`; 9.679 ms for the maximum-`bigint` `LIMIT`. **Those figures are
  answers of three different sizes, and the note did not say so when it first
  recorded them.** `LIMIT 1000` at the default `ef_search = 40` is a *forty-row*
  answer (§2): re-measured for this note on 20,000 distinct rows, it returns
  exactly 40, through the index. So 0.410 ms is the cost of reading forty rows,
  and `LIMIT 5` under that same default is the only one of the pair that is what
  it reads as. The maximum-`bigint` figure is not a forty-row answer and is not
  an index path at all: that form plans as a **Seq Scan + Sort** and returns
  *every* row the table holds — re-measured, all 20,000 rows in 14.683 ms, and
  the same shape at 4,000 rows and at 120,000. So the comparison §2 draws between
  it and the range predicate is a full-table scan against another full-table
  scan, and that is all it is: the two return different numbers of rows — all of
  them against the ones inside the tolerance — and the difference between the
  figures is the sort, not a per-row rate. Nothing here licenses comparing a
  figure taken at one `ef_search` with one taken at another, and nothing taken
  before this note should be read as if it had stated its row count.

The first fixture is `vector(3)` while the other two are `vector(128)`. HNSW behaviour
does not depend on dimension, so the post-filtering result carries over — but the
timings do, and anyone re-deriving a number should know which fixture produced it.
