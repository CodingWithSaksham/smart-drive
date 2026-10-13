# Queue message contracts

Face recognition consumes event-photo jobs from SQS, fetches each photo from
object storage, detects and embeds every face in it, matches those faces against
the registered users and publishes a result. This document is the contract on
both hops: what Events enqueues for this service, and what this service
publishes back.

**The Events producer and consumer are not implemented yet.** Nothing enqueues a
job and nothing reads a result, so this contract has not been round-tripped
against a peer. It is documented here and asserted by
`tests/unit/test_contracts.py` — a peer will be held to it when it exists, and
until then the fixtures are the only proof.

The files under `schemas/fixtures/` are the source of truth. The samples below
are those files, the invalid examples are those files, and the tests read those
files, so this document and the assertions cannot drift apart. The module that
enforces all of it is `schemas/messages.py`.

`schemas/` holds **queue message contracts**. It is not `api/schemas/`, which
holds the HTTP response shapes for `/faces`: a body on a queue and a body on a
response are different layers with different readers, and neither imports the
other.

## Job message — Events → face recognition

Queue: `SQS_JOB_QUEUE_URL`.

```json
{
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
| `schema_version` | string | Required. `"1.0"` — the only version this service speaks. |
| `job_key` | string | Required. The idempotency key: a job already recorded under it is acknowledged without being processed again. Conventionally `evt:<event_id>/photo:<photo_id>`, which this contract records but does not enforce — how a key is spelled belongs to the producer. |
| `event_id` | string | Required. The event the photo belongs to; it correlates the result. |
| `photo_id` | string | Required. Which photo of that event. |
| `bucket` | string | Required. A bare bucket name — no URL, no scheme. Separate from `object_key` so the `S3_ALLOWED_BUCKETS` allow-list can be applied to the message alone, without parsing a location. |
| `object_key` | string | Required. A bare key inside that bucket — no URL, no scheme. |
| `enqueued_at` | integer | Required. Unix seconds. |

The message carries an **object location**, never the photo: no bytes, no crop,
no embedding, no credential and no signed URL.

## Result message — face recognition → Events

Queue: `SQS_RESULTS_QUEUE_URL`.

```json
{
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
| `schema_version` | string | Required. `"1.0"`. |
| `job_key` | string | Required. The `job_key` of the job this result answers. |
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
vector.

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
  Caller text reaches a failure in exactly two places, both bounded. A **field
  name** is cut at 32 characters and the whole sentence at 256, so a key cannot
  carry a payload in a field's place — a name is still repeated, up to those 32
  characters, because naming the offending field is the point of an
  unknown-field refusal. A **`schema_version`** is quoted only when
  it is version-shaped (`1.0`, `v3.1`, `1.2.0-rc1`) and named otherwise (`a JSON
  dict`, `a string that is not a version`), so a URL under *that* key is never
  repeated — however short it is, and whatever its first characters hold.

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
| `job_unknown_version.json` | `schema_version` is `"2.0"`, a contract this service does not implement. |
| `job_version_is_an_object.json` | `schema_version` is an object — carrying image bytes — rather than a version string. |
| `job_signed_url_in_schema_version.json` | `schema_version` is a presigned URL rather than a version string. |
| `job_signed_url_in_bucket.json` | `bucket` holds an `https://` URL instead of a bare bucket name. |
| `job_signed_url_in_object_key.json` | `object_key` holds a presigned URL, signature and credentials included. |
| `job_base64_image.json` | The body carries the photo itself, base64, in an extra `image_base64` field. |
| `job_not_an_object.json` | Valid JSON, but an array: this contract is one message, not a batch. |
| `result_processing_status.json` | `status` is `"processing"`, which is a database row state and never a message state. |

Valid examples are `job_valid.json`, `result_valid.json`,
`result_valid_no_matches.json` and `result_valid_nobody_matched.json` — the last
two being the `completed` result with an empty `matches` list, once with no faces
found and once with faces that matched nobody.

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
unknown version and a location carrying a URL are all permanent — none will
succeed on a retry — and all take that path. `ContractError.code` is the name
they are counted and logged under: `invalid_message` for the base,
`unknown_schema_version` for an unrecognised version.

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
