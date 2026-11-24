# Queue message contracts

Face recognition consumes event-photo jobs from SQS, fetches each photo from
object storage, detects and embeds every face in it, matches those faces against
the registered users and publishes a result. This document is the contract on
both hops: what Events enqueues for this service, and what this service
publishes back.

**This document is the authority for both implementations.** The Events service
publishes a job for every uploaded photo and consumes the results queue, and its
README points here rather than restating the contract. The files under
`schemas/fixtures/` are the source of truth for both: the samples below are those
files, the invalid examples are those files, the tests on both sides read those
files, and the Events service vendors them verbatim — so this document, the
Python assertions and the Go decoder cannot drift apart. The module that enforces
all of it on this side is `schemas/messages.py`.

`schemas/` holds **queue message contracts**. It is not `api/schemas/`, which
holds the HTTP response shapes for `/faces`: a body on a queue and a body on a
response are different layers with different readers, and neither imports the
other.

## Two queues, four messages, and each body says which it is

Every message carries a `message_type`, required like every other field, naming
which of the four it is. The name is read **before a model is chosen** — the
mirror of the `schema_version` read, and for the same reason: a malformed body is
reported as the type it *declared*, rather than as whichever model happened to
validate first or as a list of fields it was never going to have.

| Queue | `message_type` | Published by | Consumed by |
|---|---|---|---|
| `SQS_JOB_QUEUE_URL` | `job` | Events — one per uploaded photo | face recognition's worker |
| `SQS_JOB_QUEUE_URL` | `scan_request` | face recognition's API, when a user registers | face recognition's worker |
| `SQS_RESULTS_QUEUE_URL` | `result` | face recognition's worker, for every terminal outcome | Events |
| `SQS_RESULTS_QUEUE_URL` | `presence` | face recognition's worker, for each photograph a scan found the user in | Events |

The four names are a **closed vocabulary**, and which of the two queues a name
rides is half of what it means: the same bytes read off the other queue are
refused, naming the type the body declared. A body declaring no `message_type` is
refused as well. A value outside the vocabulary is a last case of its own — it is
not a type this contract defines, and a field's name says nothing about what a
sender put in it, so it is **named and never quoted** (`job_unknown_message_type.json`
holds a presigned URL there, credentials and all, and the refusal repeats none of
it).

Both queues are read through a dispatcher: `parse_job_queue_message` for the job
queue, `parse_results_queue_message` for the results queue. Each queue has that
one entrance and no narrower parser beside it: a body is always read as the type
it declares, so a caller that "already knows" which message it holds would be one
that has yet to read the body.

## Job message — Events → face recognition

Queue: `SQS_JOB_QUEUE_URL`, `message_type` `"job"`.

```json
{
  "message_type": "job",
  "schema_version": "1.0",
  "job_key": "evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/photo:b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
  "event_id": "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f",
  "photo_id": "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
  "bucket": "smartdrive-event-photos",
  "object_key": "events/5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d.jpg",
  "enqueued_at": 1730000000
}
```

(`schemas/fixtures/job_valid.json`)

| Field | Type | Rules |
|---|---|---|
| `message_type` | string | Required. `"job"`. |
| `schema_version` | string | Required. `"1.0"` — the only version this service speaks. |
| `job_key` | string | Required. The idempotency key: a job already recorded under it is acknowledged without being processed again. Conventionally `evt:<event_id>/photo:<photo_id>`. Events mints every key in the system that way and holds a **result's** key to it exactly — `checkJobKey` compares it against `JobKey(event_id, photo_id)` and refuses anything else, since a key naming another photo would be looked up under a string that finds nothing. A job's own key is not held to it here; how a key is spelled belongs to the producer. |
| `event_id` | string | Required. The event the photo belongs to; it correlates the result. |
| `photo_id` | string | Required. Which photo of that event. |
| `bucket` | string | Required. A bare bucket name — no URL, no scheme. Separate from `object_key` so the `S3_ALLOWED_BUCKETS` allow-list can be applied to the message alone, without parsing a location. |
| `object_key` | string | Required. A bare key inside that bucket — no URL, no scheme. |
| `enqueued_at` | integer | Required. Unix seconds. |

The message carries an **object location**, never the photo: no bytes, no crop,
no embedding, no credential and no signed URL.

## Scan request message — face recognition's API → its worker

Queue: `SQS_JOB_QUEUE_URL`, `message_type` `"scan_request"`.

```json
{
  "message_type": "scan_request",
  "schema_version": "1.0",
  "user_id": "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d",
  "requested_at": 1730000010
}
```

(`schemas/fixtures/scan_request_valid.json`)

| Field | Type | Rules |
|---|---|---|
| `message_type` | string | Required. `"scan_request"`. |
| `schema_version` | string | Required. `"1.0"`. |
| `user_id` | string (uuid) | Required. The user to look for in the stored event faces. |
| `requested_at` | integer | Required. Unix seconds; the moment the registration was recorded. |

The message is published by **this service's own API**, when a user registers a
face, and it is the only message on the job queue this service produces for
itself. It says what the forward pipeline could not: a user who registers *after*
an event must still see that event's photographs, so the worker scans the faces
stored from completed jobs, and publishes one [`presence`](#presence-message--face-recognition--events)
for each photograph the user is found in.

**A scan request carries a user and a moment and nothing else.** There is no
`event_id` because the answer is not scoped to an event: the scan asks every
stored event face whether it is this user. There is no `job_key` for the same
reason a presence has none — it answers no job — and the consumer must not put it
through the job ledger, which is keyed by exactly that string.

## Result message — face recognition → Events

Queue: `SQS_RESULTS_QUEUE_URL`, `message_type` `"result"`.

```json
{
  "message_type": "result",
  "schema_version": "1.0",
  "job_key": "evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/photo:b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
  "event_id": "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f",
  "photo_id": "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
  "status": "completed",
  "faces_detected": 2,
  "matches": [
    {
      "user_id": "3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90",
      "distance": 0.18
    },
    {
      "user_id": "9f2b7e5c-1a3d-4b6f-8c9e-2d4a6b8c0e1f",
      "distance": 0.42
    }
  ],
  "error": null,
  "processed_at": 1730000004
}
```

(`schemas/fixtures/result_valid.json`)

| Field | Type | Rules |
|---|---|---|
| `message_type` | string | Required. `"result"`. |
| `schema_version` | string | Required. `"1.0"`. |
| `job_key` | string | Required. The `job_key` of the job this result answers, and held to `evt:<event_id>/photo:<photo_id>` exactly by Events — see below. |
| `event_id` | string | Required. Copied from the job. |
| `photo_id` | string | Required. Copied from the job. |
| `status` | string | Required. `"completed"` or `"failed"` and nothing else. |
| `faces_detected` | integer | Required. How many faces the detection stage found; `0` is a normal outcome. |
| `matches` | array | Required. Zero or more `{"user_id": <uuid string>, "distance": <number>}` objects. May be empty. |
| `error` | string or null | Required. `null` when the status is `completed`; the machine-readable failure `code` when it is `failed`. Never a human sentence. |
| `processed_at` | integer | Required. Unix seconds. |

`matches` is ordered by ascending `distance`, best first — that is
`indexer/matching.py`'s rule rather than something this contract enforces, and
it is what makes the list readable as a ranking. `indexer/results.py` publishes
the list as it receives it, so the ordering is applied in exactly one place: a
re-sort belongs in `matching.py`, not in the publisher. Which `error` code pairs
with the `failed` status is the producer's obligation for the same reason; the
model does not cross-check the two fields.

**A result is published for every terminal outcome.** A photo with no faces
(`result_valid_no_matches.json`) and a photo whose faces match nobody
(`result_valid_nobody_matched.json`) both produce `completed` with an empty
`matches` list — that is how Events tells "processed, nothing found" apart from
"still pending". Only a permanent failure produces `failed`.

`status` never takes a third value. The database's own row state
(`database.models.JobStatus`) has a `processing` member, which describes a job
inside this service while it is running; it is never a message state, and the
wire contract does not reuse that enum.

### `job_key` is held to the key this message's own ids build

`checkJobKey` on the consuming side requires a result's `job_key` to equal
`evt:<event_id>/photo:<photo_id>` **exactly** — the two ids the same message
carries, in that spelling. The same UUID written another way, or a key naming
another photo, is refused: Events resolves the photo behind a result by looking
that key up, so a mismatch would record a result under one string and look it up
under another, and the matches would land with no photo to apply them to.

That rule is why a `presence` is a type of its own. A scan's finding answers no
job, so it could not carry an honest `job_key`, and a result-shaped body without
one is not a result.

## Presence message — face recognition → Events

Queue: `SQS_RESULTS_QUEUE_URL`, `message_type` `"presence"`.

```json
{
  "message_type": "presence",
  "schema_version": "1.0",
  "event_id": "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f",
  "photo_id": "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
  "user_id": "0a1b2c3d-4e5f-4a6b-8c7d-9e0f1a2b3c4d",
  "distance": 0.24,
  "matched_at": 1730000020
}
```

(`schemas/fixtures/presence_valid.json`)

| Field | Type | Rules |
|---|---|---|
| `message_type` | string | Required. `"presence"`. |
| `schema_version` | string | Required. `"1.0"`. |
| `event_id` | string | Required. The event the stored face was indexed under, which is how Events finds the photo. |
| `photo_id` | string | Required. The photo the stored face was indexed under. |
| `user_id` | string (uuid) | Required. The user the scan found in that photograph. |
| `distance` | number | Required. The scan's cosine comparison against the photograph's **closest** stored face — the best of that user's faces in it, and the value the finding is ranked by. Finite — see [the score is a distance](#the-score-is-a-distance). |
| `matched_at` | integer | Required. Unix seconds at publication. |

A presence is what a `scan_request` produces: the user registered after the
event, the photo was processed before they existed, and the match the scan found
is being added to it now. It is published once per **photograph** the user is
found in, never once per face: the photograph's stored faces are answered
together, and the distance it carries is the **closest** of them, because
several of a photograph's faces resembling one user is one finding rather than
several — the same reduction the forward path makes when it reports one entry
per user per photograph.

**A presence must not go through the result path.** It is not a result for a
photo: the photo was completed long ago and already has a set of matches. So
Events applies a presence **without** recording it in `processed_results` — that
ledger is keyed by `job_key` and answers "has this job already been applied", and
a presence has no job to name — and **without** `ReplaceMatches`, which makes a
photo's matches exactly the ones a result carries. A presence **adds** one match
to a photo, and a second delivery of the same presence is the same single match,
not a set that replaces what is stored. Two consequences follow, and both are
deliberate: a presence can never be withdrawn (nothing removes it, not a
reprocess and not a later result), and a rerun of the forward pipeline's result
for that photo does not remove it either.

### How Events applies a presence

**The write is one upsert, and the row records which path wrote it.** A presence
is stored as a single row keyed on `(photo_id, user_id)` — the identity of a
match — so the key is also the idempotence: a redelivery corrects the distance
on the row that is already there rather than adding a second row for the pair,
and no other row of the photograph is touched. `photo_faces.source` marks which
path wrote it — `'result'` for a row the forward pipeline wrote, `'presence'`
for one a retroactive match wrote — and that column is what lets the forward
path replace its own answer without destroying an answer it was never given.
`ReplaceMatches` makes a photograph's matches exactly the ones a result carries,
so it deletes the rows its own list does not name, and it holds that delete to
`source = 'result'`: a result produced before the user registered cannot name
them at all, so a delete over every row of the photograph would remove a match
the result had no way to report, and nothing would put it back — the scan that
found it has already run, and the registration that asked for it happens once.

**The guard is a column rather than a clock**, which is worth recording because
the clock is the obvious thing to reach for: comparing the row's `updated_at`,
this service's clock, against the result's `processed_at`, the peer's clock,
would decide the same question by comparing two machines' clocks, where the
ledger's own comment is explicit that ordering has to "compare like with like".
The column answers "who wrote this row" directly and needs no clock at all, and
it is deliberately not among the columns the upsert's conflict updates. **That
makes the mark permanent in both directions, and the second is the surprising
one.** A row a result wrote stays a result's even when a presence arrives for the
same user, so the forward path keeps replacing it and a redelivered presence
corrects only the distance. A row a *presence* wrote stays a presence's: a later
`ReplaceMatches` never deletes it — its delete is scoped to `source = 'result'` —
and where a result's list does name that same user the upsert corrects the
distance on the presence's row without claiming it, so the row remains a
presence's for good, through every reprocess after it. That is the direction to
fail in under reordered messages, because a match withdrawn by a later forward
result could never be restored — the scan that found it has already run, and the
registration that asked for it happens once — but it does mean a photograph whose
job is re-run keeps a retroactive match that the re-run's own result did not
report, and it is the reason a presence can never be withdrawn.

**No photograph's status moves.** The additive upsert is the whole of the write:
no transition, no completion, no failure. A photograph the forward path failed
stays failed, and one still in flight simply gains a row — a presence is not
news about a job, because the photograph was finished before the user it names
existed.

**Nothing about it enters `processed_results`.** That ledger is keyed on
`job_key` alone and answers one question, whether this job has already been
applied; a presence answers no job, so there is no key under which it could
honestly be claimed, and an invented one is worse than none. The ledger resolves
every delivery of a key against what it already holds under that key, so a
presence's claim is a row the ledger then argues with — and the delivery that
pays for it is a real result's. A result whose key a presence had claimed reads
as a stale duplicate, and a duplicate is acknowledged **without being applied**,
which is the ledger's whole purpose; its outcome would then vanish with no error
anywhere, on neither side of the queue.

### A presence can never be withdrawn

Nothing removes a `source = 'presence'` row on its own: not a reprocess of the
photograph, which replaces only the rows a result wrote; not a later result, for
the same reason; not a rerun of the scan, which can only repeat or correct the
match it found and never take one away. Deleting the photograph — or the event
that holds it — takes the row with it, and nothing short of that does.

**A false accept is therefore permanent**, and a deployment turning the scan on
is choosing that too: the row stays until someone deletes it, and no rerun will.
That is the price of a row the forward path cannot erase, since a row it cannot
erase is one nothing else in the pipeline will revise either — and it is said
here rather than left to be discovered.

### The refusals a presence can draw

Events refuses a presence it can never apply under one of two codes, both
permanent and both naming the field `photo_id`:

- `unknown_photo` — no photograph row holds the `photo_id` the message names. A
  photograph row is written before its job is published, so a message naming one
  that is not there is naming a row that is gone — its event was deleted, and
  the photograph with it — and redelivering cannot bring it back.
- `identifier_mismatch` — the message's `event_id` is not the event the stored
  photograph belongs to. The pair is the peer's copy of what Events stored, so a
  disagreement is a forged or corrupt body, and applying it would attach a match
  to a photograph, and so to an event, the user has nothing to do with.

Neither is retried. The refusal is permanent, so the delivery is logged under
its code and the message is acknowledged rather than left for redelivery —
except on the one delivery redrive will not repeat, which is left for the
dead-letter queue instead. Nothing is published in answer: the results queue
runs one way, and a refused presence has nobody to tell.

The result path's own refusals cannot arise here. A presence carries no
`job_key`, so no lookup of one can fail, and it reports nothing about
processing, so no lifecycle move can be refused.

### The score is a `distance`

`distance` is the index's cosine distance between a detected face and a
registered user: **lower is better**, and `0.0` is identical. It is never named
or derived into a `confidence`, which would rank in the opposite direction
(issues #15 and #25) — a consumer that read one as the other would invert every
match. The tests assert both halves of that rule: `distance` is present, and no
field, nested model or fixture carries `confidence`.

It is also a **finite** number. NaN and the two infinities are refused where a
match is built (`Match` sets `allow_inf_nan=False`), because all three would
serialise to `null` — a body this document's own parser refuses — so a match
carrying one could not be read back off the queue.

A match carries a user id and a distance and nothing else: no name, no image, no
vector. A `presence` carries the same kind of measurement under the same name and
held to the same rule, because it is the same index's comparison — against the
faces the scan probed rather than the ones the forward pipeline matched, and
reduced the same way, to one number per photograph at that user's closest face
among them.

## Validation rules

Enforced by `schemas/messages.py` for both directions:

- The body must be a single JSON **object**. A truncated or plain-text body is
  refused, and so is a batch wrapper (a JSON array). Only the array has a
  fixture — the truncated body is asserted in the test module directly, because
  a file that is not JSON has no place in a directory of JSON fixtures.
- `schema_version` must be `"1.0"`. It is read before the rest of the message,
  so a body from a contract this service does not implement is reported as an
  unknown version rather than as a list of fields it was never going to have. A
  body with no `schema_version` at all is treated the same way: without it there
  is no contract to read the body against.
- `message_type` must be one of the four names, and it must be one **that rides
  the queue the body arrived on**. It is read next, before a model is chosen, so a
  malformed body is reported as the type it declared. A body declaring no type is
  refused: without it there is nothing to read the body against, and picking
  whichever model happened to validate would answer a message nobody sent. A body
  naming the other queue's type is refused by name — the name is one of four
  fixed strings, so repeating it cannot carry anything a sender chose — while a
  value outside the vocabulary is a payload in the field's place and is **named,
  never quoted**.
- **Every field is required.** There are no optional fields: `matches` may be
  empty and `error` may be null, but neither may be absent, so a consumer reads a
  field without first asking whether the producer sent it.
- **Unknown fields are refused** at every level. This is the guard against a
  producer that helpfully embeds the image, the vector or a renamed score in the
  message.
- `bucket` and `object_key` must not carry a URL scheme (`://`). A signed URL
  looks legitimate *inside* a legitimate field, so the unknown-field check passes
  it straight through; this is the guard that refuses it. It is a separate check
  from the one above, and both are needed.
- A failure carries neither the body nor the value behind it: an error names the
  field that failed and why, and the underlying validation error — which does
  echo the input it refused — is described and dropped rather than chained.
  Caller text reaches a failure in exactly three places, all bounded. A **field
  name** is cut at 32 characters and the whole sentence at 256, so a key cannot
  carry a payload in a field's place — a name is still repeated, up to those 32
  characters, because naming the offending field is the point of an
  unknown-field refusal. A **`schema_version`** is quoted only when
  it is version-shaped (`1.0`, `v3.1`, `1.2.0-rc1`) and named otherwise (`a JSON
  dict`, `a string that is not a version`), so a URL under *that* key is never
  repeated — however short it is, and whatever its first characters hold. A
  **`message_type`** is repeated only when it is one of the four names this
  contract defines, and named rather than quoted otherwise — a field's name says
  nothing about what a sender put in it, and `job_unknown_message_type.json`
  carries a presigned URL there to prove it.

### Unknown version

An unrecognised `schema_version` raises `UnknownSchemaVersionError`, whose
`code` is `unknown_schema_version` and whose `permanent` is `True`. It is a type
of its own rather than the base `ContractError` because a message from a future
or foreign contract is not corrupt, and a consumer may want to count it apart.
It is **not** retried: redelivering it cannot teach this deployment a version it
does not have.

That failure quotes the version it received when it is version-shaped — a wrong
version is exactly what an operator needs to see during a rolling deploy — up to
64 characters of it, which is only there so an absurd number cannot make the
failure long. Anything else is named and not shown (`a JSON dict`, `a string that
is not a version`), since a field's name says nothing about what a sender put in
it. A length cap alone would not do: a URL carries credentials in its first few
characters and a signature can sit early in a query, so nothing that is not a
version is repeated at all.

## Invalid examples

Each file under `schemas/fixtures/` is one case, named for what it
demonstrates. All of these are refused.

| Fixture | Why it is invalid |
|---|---|
| `job_missing_event_id.json` | No `event_id`, so no result could be correlated with an event. |
| `job_missing_photo_id.json` | No `photo_id`, so nothing says which photo of the event was processed. |
| `job_missing_job_key.json` | No `job_key`, so the job has no idempotency key. |
| `job_missing_bucket.json` | No `bucket`; the location is two separate required fields. |
| `job_missing_object_key.json` | No `object_key`; the location is two separate required fields. |
| `job_missing_message_type.json` | No `message_type`, so the body never says which of the two types on this queue it is. |
| `job_unknown_message_type.json` | `message_type` holds a presigned URL: the vocabulary is four fixed names, so a value outside it is a payload in the field's place and is named rather than quoted. |
| `job_unknown_version.json` | `schema_version` is `"2.0"`, a contract this service does not implement. |
| `job_version_is_an_object.json` | `schema_version` is an object — carrying image bytes — rather than a version string. |
| `job_signed_url_in_schema_version.json` | `schema_version` is a presigned URL rather than a version string. |
| `job_signed_url_in_bucket.json` | `bucket` holds an `https://` URL instead of a bare bucket name. |
| `job_signed_url_in_object_key.json` | `object_key` holds a presigned URL, signature and credentials included. |
| `job_base64_image.json` | The body carries the photo itself, base64, in an extra `image_base64` field. |
| `job_not_an_object.json` | Valid JSON, but an array: this contract is one message, not a batch. |
| `result_processing_status.json` | `status` is `"processing"`, which is a database row state and never a message state. |

One case has no fixture, because no file can express it: a body that is
otherwise valid but reads off the **wrong queue** is refused, naming the type it
declared. The same rules read both ways — `scan_request_valid.json` and
`presence_valid.json` are each asserted against the other queue's dispatcher —
and both queues are asserted in `tests/unit/test_contracts.py` and across a real
SQS hop in `tests/integration/test_contracts_e2e.py`.

Valid examples are `job_valid.json`, `scan_request_valid.json`,
`result_valid.json`, `presence_valid.json`, `result_valid_no_matches.json` and
`result_valid_nobody_matched.json` — the last two being the `completed` result
with an empty `matches` list, once with no faces found and once with faces that
matched nobody.

## Failure classification

`indexer/sqs.py` splits every failure of a **parsed** job into **permanent** —
publish a terminal `failed` result carrying the failure's code, then delete the
message, do not retry — and **transient**, which publishes nothing and leaves the
message for SQS to redeliver.

One delivery is excepted from the delete in **either** polarity: the one whose
`ApproximateReceiveCount` has reached the redrive policy's `maxReceiveCount`.
Redrive will not repeat it, so the message is left for the DLQ rather than
acknowledged and the delivery is counted as a DLQ event — for a permanent failure
as much as for a transient failure that has run out of attempts.

A message that **never parsed** is a third case, and neither half of that rule
applies to it. A result carries `job_key`, `event_id` and `photo_id` as required
fields, and a body that failed validation holds none of them, so there is nothing
to correlate a result with and nobody to tell: no result is published, the
message is not deleted, and the failure's bounded `code` is logged and counted
while the message stays for redrive. An unparseable body, a missing field, an
unknown version, a declared type from the other queue and a location carrying a
URL are all permanent — none will succeed on a retry — and all take that path.
`ContractError.code` is the name they are counted and logged under:
`invalid_message` for the base, `unknown_schema_version` for an unrecognised
version.

A **scan request** is on the job queue and takes the same third path for the same
reason: it carries no `job_key`, so a body that never parsed holds nothing that
could be correlated, and none of the three rules above can be applied to it. A
**presence** never appears here at all: it is published rather than consumed, and
the classification this section describes belongs to the job queue.

The transient side of the taxonomy — a network error, B2 returning 5xx **or
refusing the credential the request carried**, a database that is down — belongs
to the storage and inference layers, which raise their own types under their own
rules. A credential refusal is transient on purpose: the bytes are the same bytes
on the next delivery and what changes is a credential an operator can repair,
where the permanent mark this service used to carry discarded the photo on its
first delivery with nothing left to look at; two failures on the matching path
carry neither a code nor a polarity and are classified explicitly by the consumer
(`InferenceError` transient, `IncompatibleVectorError` permanent). The queue's
`maxReceiveCount` and redrive policy are deployment-owned and are not part of
this contract — but they are what the consumer reads to learn which delivery is
the last one, and on that delivery a transient failure is published as terminal
so Events is not left waiting for a result that SQS will never let through
again.

**The policy is required, not a preference.** With no `RedrivePolicy` on the job
queue there is no `maxReceiveCount` to read, so no delivery is ever the last one:
the paragraph above does not apply, a poisoned message is redelivered until the
queue's retention expires, nothing is ever moved to a dead-letter queue, and the
DLQ event the worker counts — the line an alarm is built on — is never counted. A
deployment that leaves the policy off has a worker that retries forever and no
evidence of it anywhere. Provisioning the DLQ and the policy that names it is
part of standing this service up — `docker-compose.test.yml` creates both queues,
the dead-letter queue and the policy itself in its one-shot `localstack-init`, and
a deployment provisions the same shape for whatever queues `SQS_*` points at — and
`tests/integration/test_pipeline.py` provisions it the same way and then asserts
the consumer can read it.

Two details of reading that policy are the consumer's rules rather than the
platform's: a policy that cannot be parsed, and a maximum that is not a positive
integer, are both treated as *no* policy rather than as a maximum of one —
guessing downward would publish a terminal result for a delivery redrive was
still going to repeat.
