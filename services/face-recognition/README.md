# Face recognition

Two processes from one image:

- **the API** (`uvicorn main:app`) — registers a user's face from one uploaded
  photo, and answers the probes;
- **the worker** (`python worker.py`) — consumes event-photo jobs from SQS, finds
  the faces in each photo, matches them against the registered users, and
  publishes a result.

A registration keeps a 128-dimensional vector and the identity of what produced
it, and nothing else. An event photo is decoded, matched and dropped: this
service never writes an object, never stores a photo, a crop or an event face,
and publishes back to the queue only a result that carries the job's correlation
and outcome — the matching part of it, `matches`, being a `{user_id, distance}`
list and nothing else.

```
Events ──job──▶ job queue ──▶ worker ──▶ B2/S3 (read the photo)
                               │              │
                               │       decode, detect, embed, match
                               ▼
                          result queue ──result──▶ Events

Clients ──▶ Caddy /api/faces/* ──▶ API (registration, /healthz, /ready)
```

## Contents

| Document | What it covers |
|---|---|
| `docs/contracts.md` | the job and result payloads, the fixtures, every invalid example and why |
| `docs/readiness.md` | what each process reports, and what it deliberately does not check |
| `docs/model-upgrade.md` | everything that must happen before a change that moves the embedding space |
| `.env.example` | every setting, with the container and host values side by side |

**The Events producer and consumer do not exist yet.** Nothing enqueues a job
and nothing reads a result, so the queue contract is documented and asserted
against `schemas/fixtures/` rather than round-tripped against a peer. The worker
itself is exercised end to end — `tests/integration/test_worker_e2e.py` drives it
against LocalStack — but that is this service talking to itself.

## What is never kept, in any sink

The photo a user registers is read once and dropped; the photos the worker
fetches are read once and dropped. Concretely, in every place this service
writes:

- **Logs** carry the job's correlation (`event_id`, `photo_id`, `job_key`, each
  cut at 128 characters), the stage, counts and failure *codes* — never image
  bytes, a crop, an embedding, a credential, a token or a signed URL. An
  exception is named by its type and its own text is never rendered, because
  that is where a credential or a signed URL lives. The one line that names a
  user id is the signup flow's `stored face embedding for user …`.
- **Metric labels**: the only label this service defines is `category`, whose
  values come from a closed vocabulary of its own failure codes — anything else
  is counted as `other`. No user id, and no object key, is ever a label.
- **The database** holds one row per registered user (the user id, the 128-d
  vector, the triple identifying what produced it, timestamps) and the job
  ledger keyed by `job_key`. No photo, no crop, no event face, no signed URL, no
  credential.
- **Object storage** is read-only here: no code path in this service writes an
  object.
- **API responses** carry the user id and the identity of the stored vector on
  success, and a code plus a sentence this service wrote on failure — never a
  photo, a crop, an embedding, a token or a signed URL.

The queue contracts enforce the same rule at the boundary: `bucket` and
`object_key` are bare names, and a `://` anywhere in them is refused; unknown
fields are refused at every level, so a producer cannot smuggle an image, a
vector or a signed URL into a job; and a result's `matches` carry a user id and
a distance and nothing else — the message around them carries the correlation
and the outcome, never a photo, a vector or a URL.

## HTTP

| Route | Auth | What it does |
|---|---|---|
| `POST /faces/register` | Bearer access token | Registers the token's user from one uploaded photo (`multipart/form-data`, field `image`) and answers `201` with the id and the identity of the vector now stored. |
| `GET /healthz` | none | Liveness. Answers `200` always and checks nothing. |
| `GET /ready` | none | Readiness. `200` when the model is loaded and the database answers as one this service can use, `503` otherwise, naming which check failed. |
| `GET /metrics` | none | Prometheus exposition. Served in-network; deliberately not published at the edge (see below). |

The registration photo must hold **exactly one face**. None, or more than one, is
refused — a registration never picks a face out of several, because "which of
these people is the user" is not a question it may answer. A second registration
replaces the user's row rather than adding one. Refusals answer with the status
the failure means and a body of `{"code": ..., "detail": ...}`: `400`
unreadable, `413` over the byte or pixel limit, `422` no face or several, `500`
the vector could not be stored, `503` the engine or the allocator failed — worth
retrying. `401` comes from the auth gate, which verifies the token against
auth-service's JWKS. The route's own OpenAPI description carries the full list.

Behind Caddy the public URLs are `/api/faces/register` and the two probes at
`/api/faces/healthz` and `/api/faces/ready`, and the strips differ between them:
registration lives under this service's own `/faces` prefix, so its route
(`caddy/Caddyfile`) strips only `/api` and `/faces/register` is what reaches the
API, while the probes sit at the root and take the full `/api/faces` strip.

## The event pipeline

One job names one photo by `bucket` + `object_key`; the message carries the
location and never the bytes. In order: the worker fetches the object (only from
a bucket in `S3_ALLOWED_BUCKETS`), decodes it once, detects every face and embeds
each one, asks PostgreSQL for the `MATCH_NEIGHBOURS` registered users nearest to
each face while dropping anyone past `MATCH_MAX_DISTANCE` cosine distance,
collapses the answer to one entry per user at that user's smallest distance, and
publishes the result. Nothing is persisted on that path: faces, crops and
vectors stay in the process, and the photo is never written anywhere.

The score is a **distance**: lower is better, `0.0` is identical, and nothing is
ever relabelled a `confidence` — the two rank in opposite directions.
`distance` is the index's cosine distance over unit-normalised vectors; the
index is built with `vector_cosine_ops` and the query asks for
`cosine_distance`, so the metric is one thing end to end.

Zero faces is a normal outcome, not a failure: a photo with no faces, and a
photo whose faces match nobody, both produce `completed` with an empty `matches`
list — that is how Events tells "processed, nothing found" apart from "still
pending". Only a permanent failure produces `failed`.

## Retries, the last delivery, and the dead-letter queue

A message that parsed is one of two things. A **permanent** failure (the object
is not there, the bytes are not an image, the stored vectors are from another
model) publishes a terminal `failed` result carrying the failure's code and then
deletes the message. A **transient** one (a 5xx from B2, a decoder out of
memory, inference failing for reasons about the worker) publishes nothing and
deletes nothing: the queue redelivers it.

A message that **never parsed** is a third case and takes neither path. A result
must carry `job_key`, `event_id` and `photo_id`, and a body that failed
validation holds none of them, so there is nobody to tell: no result is
published, the message is not deleted, and the failure's bounded code is logged
and counted while redrive carries the message towards the DLQ.

The delivery whose receive count has reached the queue's `maxReceiveCount` is
the last one, and it is treated differently in both polarities: a transient
failure on it is published as terminal (so Events is not left waiting for a
result SQS will never deliver again), and the message is **not** deleted, so
redrive still collects the payload an operator reads. That delivery is counted
as a dead-letter event.

**A job that ends in the DLQ un-published leaves the Events service waiting
forever** — nothing will ever tell it about that photo. That is why the DLQ
needs an alarm, and why Events needs a read-timeout on its own side.

**The redrive policy is deployment-owned, and it is required, not decoration.**
`maxReceiveCount` and the dead-letter queue it names are properties of the
queue(s) `SQS_JOB_QUEUE_URL` points at, not of this service. With no
`RedrivePolicy` there is no maximum to read, so **no delivery is ever the last
one**: a poisoned message is redelivered until the queue's retention expires,
nothing is ever moved to a dead-letter queue, and the
`face_recognition_dlq_events_total` counter — the line this service tells you to
build an alarm on — never moves. Nothing fails loudly; the service just never
uses its DLQ.

Provisioning it is part of standing the service up:

- `docker-compose.yml` carries a one-shot `localstack-init` service that creates
  `job-queue`, `results-queue`, `job-queue-dlq`, the redrive policy
  (`maxReceiveCount: 5`) and the bucket, and the worker waits for it to finish.
- the CI job's "Create the queues and the bucket in LocalStack" step does the
  same thing with the AWS CLI, and is the form to copy for real queues.
- `docker-compose.test.yml` **starts empty**, and nothing in it creates the pair
  a run needs: the queues its integration tests make are their own — one per
  module, uniquely named (`pipeline-<uuid12>`, `sqs-consumer-<uuid12>`,
  `worker-e2e-<uuid12>`, `contracts-<uuid12>`) and deleted in teardown — while
  the fixed `job-queue` / `results-queue` pair is created by CI in CI's own
  LocalStack and by a host run, with the commands under **Running it** below. A
  worker pointed at a bare SQS with no queues exits non-zero on
  `QueueDoesNotExist` by design — the messages stay where a fixed worker will
  find them.

Duplicates are possible and expected: SQS is at-least-once, and the ledger in
`processed_jobs` (keyed by `job_key`) is what turns a redelivery into an
acknowledgement rather than a second match. `docs/contracts.md` states the whole
rule, including what the consumer does when it cannot read the policy.

## Configuration

Every setting is listed with its default in `.env.example`, and `config.py`
refuses to start on one that is missing. These have **no default, deliberately**:

| Setting | Why it has none |
|---|---|
| `POSTGRES_DSN`, `SQS_JOB_QUEUE_URL`, `SQS_RESULTS_QUEUE_URL`, `JWKS_URL` | no value would be right for every deployment |
| `S3_ALLOWED_BUCKETS` | a JSON list of the buckets this service may read from; the fetch is refused for any other name |
| `MATCH_MAX_DISTANCE`, `MATCH_NEIGHBOURS` | the deployment owns the tolerance, and a default would silently decide who matches whom |

**`MATCH_MAX_DISTANCE` is a cosine distance, and the value a local run ships
(0.078) is a development placeholder, not a calibration.** dlib's familiar 0.6
is an *L2* figure from before this service normalised its vectors, and the two
metrics are not interchangeable: for unit vectors `cosine = L2² / 2`, so 0.6
converts to 0.18 — convert a tolerance you are carrying over, never copy it.
0.18 is measured to admit a crop of the photo's own background (0.108–0.153 on
`tests/data/sample_face.jpg`, against 0.75+ for unrelated vectors), which is why
the placeholder sits below it. No evaluation data ships with this repository, so
**no number here is evidence about a population**: a deployment sets both values
from its own data and its own false-accept/false-reject trade-off. There is
deliberately no band table in this document to copy a number out of.

Two things that look like settings and are not:

- **the embedding width is a code constant** — `EMBEDDING_DIM` in
  `indexer/inference.py` and `database/models.py`, plus the column type and the
  `ck_embedding_dim` constraint in `migrations/versions/001_initial.py`. A width
  change is a code change and a new revision, never an environment variable.
- **the preprocessing version a row records is derived**, not typed:
  `Config.recorded_preprocessing_version` composes the configured base with
  `FACE_DETECTION_MODEL` and `NUM_JITTERS`, because both of those move the
  encoding. Read `docs/model-upgrade.md` before changing anything in that
  paragraph — it is the one change in this service that can corrupt every match
  silently.

The API holds **no storage credentials**: no route of it reads an object. The
bucket is read by the worker alone, which takes its key pair from
`B2_ACCESS_KEY_ID`/`B2_SECRET_ACCESS_KEY` when both are set and otherwise from
botocore's standard chain. SQS has no key pair in the configuration at all.

## Running it

### In containers

From the repository root. The `-p smartdrive` is what puts this stack in the
same compose project as the rest of the repository, which is what lets Caddy
reach the API. Run the same file without it and compose names the project after
the service directory instead — `face-recognition`, which is the project the test
stack below already occupies and in which both files declare a `localstack` — so
`up -d` there recreates that stack's LocalStack from this file's definition, a
service that publishes no port, and `4566` goes with it.

```bash
docker compose -p smartdrive -f services/face-recognition/docker-compose.yml up -d --build
```

That starts this service's pgvector Postgres, its LocalStack, the one-shot
`localstack-init` (queues, dead-letter queue, redrive policy, bucket), the API
and the worker. **On a fresh volume the database has no schema yet** — `/ready`
answers `503` with `"database": false` until the migration has run:

```bash
docker compose -p smartdrive -f services/face-recognition/docker-compose.yml exec api alembic upgrade head
```

The database this stack uses is the compose file's own `face-recognition-pgdata`
volume — named that rather than the generic `pgdata`, which
`docker-compose.test.yml` claims for the test database. Removing volumes starts
the next run from an empty database, and the migration has to run again.

The API publishes no host port. Through Caddy — `caddy/Caddyfile`, run by the
repository's root `docker-compose.yml`, which proxies `/api/faces/*` here — with
`api.smartdrive.app` pointed at `127.0.0.1` in `/etc/hosts` as that file
describes; the `--resolve` below does the same for one request:

```bash
curl -sk --resolve api.smartdrive.app:443:127.0.0.1 https://api.smartdrive.app/api/faces/healthz
curl -sk --resolve api.smartdrive.app:443:127.0.0.1 https://api.smartdrive.app/api/faces/ready
```

`/api/faces/metrics` answers `404` at the edge on purpose: the exposition is
scraped in-network and carries interpreter and process detail that no public
path should publish. From inside the network instead:

```bash
docker compose -p smartdrive -f services/face-recognition/docker-compose.yml exec worker python -c "import httpx; print(httpx.get('http://localhost:9100/metrics').text)"
```

A registration needs a valid access token from auth-service, which is why the
container run of this service alone cannot register anyone: `JWKS_URL` names
auth-service, and that name only resolves in the full project.

### On the host

The host run reaches a database and a queue through published ports, and the
container stack above publishes none — so it uses the **test** stack, which
publishes `5432` and `4566`. That stack comes up with nothing in it.

The queue commands include the dead-letter queue and the redrive policy, not
just the two queues: with no `RedrivePolicy` there is no `maxReceiveCount` to
read, so no delivery is ever a job's last one and the dead-letter path this
document describes does not exist to be exercised. The shape below is the
compose file's `localstack-init` and CI's, step for step.

```bash
# from services/face-recognition
docker compose -f docker-compose.test.yml up -d
docker compose -f docker-compose.test.yml exec -T localstack awslocal s3 mb s3://smartdrive-event-photos
jobs_url=$(docker compose -f docker-compose.test.yml exec -T localstack awslocal sqs create-queue --queue-name job-queue --output text --query QueueUrl)
docker compose -f docker-compose.test.yml exec -T localstack awslocal sqs create-queue --queue-name results-queue
dlq_url=$(docker compose -f docker-compose.test.yml exec -T localstack awslocal sqs create-queue --queue-name job-queue-dlq --output text --query QueueUrl)
dlq_arn=$(docker compose -f docker-compose.test.yml exec -T localstack awslocal sqs get-queue-attributes --queue-url "$dlq_url" --attribute-names QueueArn --output text --query 'Attributes.QueueArn')
docker compose -f docker-compose.test.yml exec -T localstack awslocal sqs set-queue-attributes --queue-url "$jobs_url" --attributes "{\"RedrivePolicy\":\"{\\\"deadLetterTargetArn\\\":\\\"$dlq_arn\\\",\\\"maxReceiveCount\\\":\\\"5\\\"}\"}"
```

Then a `.env` whose values point at those ports. `.env.example` documents both
runs side by side — the container values are active and the host-run block at the
bottom of that file is commented out — so **the plain copy is the container's
file**, and it names compose hostnames that do not resolve from here. Write the
host file with the command below instead: it comments the container values out,
uncomments the host values, and drops the result in `.env`.

```bash
# .env for the host run: the container values commented out and the host
# values switched in, both of them the file's own two blocks
keys='POSTGRES_DSN|SQS_JOB_QUEUE_URL|SQS_RESULTS_QUEUE_URL|SQS_ENDPOINT_URL|B2_ENDPOINT_URL|JWKS_URL'
sed -E "1,/^# --- Host run/ s/^($keys)=/# \1=/" .env.example \
  | sed -E "/^# --- Host run/,\$ s/^# ($keys)=/\1=/" > .env
```

**Anything that imports the service reads the settings first, including
alembic**, so with no `.env` and nothing exported, every one of these exits `1`
with pydantic's `Field required` for the settings that have no default — before
it reaches the database. With `.env` in place:

```bash
uv run alembic upgrade head
uv run uvicorn main:app
```

The worker is the second process, and it needs AWS credentials **in its
environment**: its queue client uses botocore's standard chain and this service
carries no key for it (production supplies an instance or task role, which is
why nothing here is configured). `B2_ENDPOINT_URL` in the host-run `.env` is
what points object storage at LocalStack.

```bash
AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1 uv run python worker.py
```

It logs `worker ready: the face model is loaded` once and then polls. A worker
that cannot load the model exits non-zero before taking anything off the queue,
and a worker whose first poll is refused (no queue at that URL) exits non-zero
too. Both are one `CRITICAL` line naming the failure's type and nothing else,
and both are restarts rather than degraded service: the messages are still on
the queue where a fixed worker will find them.

A `.env` file in this directory reaches a container run by **two** paths, and the
second one is not about settings the file does not name. `docker-compose.yml`'s
`env_file` forwards the whole file into both containers, which is deliberate; and
compose's own `${VAR:-default}` interpolation reads the same `.env` while it
parses the file, so the settings the compose file *does* name are redirected by
it too. Measured with `docker compose config` and a host-run `.env` in place:
`POSTGRES_DSN`, `SQS_JOB_QUEUE_URL`, `SQS_ENDPOINT_URL`, `B2_ENDPOINT_URL` and
`JWKS_URL` all resolve to `localhost` for both services — `environment` outranks
`env_file`, so interpolation is the only path by which `.env` can win, and on its
own it is enough. That is not cosmetic: do the host run above, leave `.env` in
place and start the container stack, and the API is given a DSN of `localhost`
*inside its container*, so `/ready` answers `503`, while the worker cannot reach
its queue. Delete the file, or move it aside, before a container run.

### Tests

```bash
uv run pytest tests/ -m unit          # doubles every collaborator; no services needed
uv run pytest tests/ -m integration   # needs docker-compose.test.yml's containers up
uv run pytest tests/ -m smoke         # loads the real dlib model over tests/data/sample_face.jpg
```

`tests/conftest.py` pins every required setting before the service is imported,
so an exported value or a `.env` in this directory cannot change what the suite
asserts. The integration group creates the queues and buckets it needs itself,
against the same LocalStack the host run uses; the smoke group loads the real
dlib model — the one the image compiles — over the committed photograph. CI runs
the three groups in this order, and then fails if any test belongs to none of
them.

## Readiness, and what each process reports

The two processes answer *can this process do its job right now?* in two
different ways, because only one of them can be asked over a socket. The full
contract is `docs/readiness.md`; the short version:

- The **API** answers `/healthz` (liveness — it touches nothing, so a database
  that is down does not get the process killed) and `/ready` (readiness — the
  model is loaded, and one round-trip asks PostgreSQL for the `vector`
  extension, because a database that answers without it is reachable and not
  ready). Both checks run on every request, both are reported, and neither body
  carries anything but the verdict.
- The **worker** runs no probe and serves no route. Its readiness is a log line
  once the model has loaded, and a non-zero exit when it has not. It does bind
  its metrics port, which is a scrape target and explicitly **not** a health
  check: the metrics client answers *every* path with the exposition, so a
  health check pointed at it would report a worker with no model as healthy.
- Neither probe checks object storage or auth-service. A bucket that cannot be
  reached fails the job that needed the photo; an auth-service outage is
  answered per request. Both are deliberate — a probe that removes a process
  from rotation over one dependency removes the work that never needed it.

## Observability

**Which process exposes what.** `GET /metrics` is served by both, and their
contents differ. The worker reports the consumer's counters — messages received,
results published, duplicates, retries, refusals, reused keys, and
`face_recognition_dlq_events_total` — because those numbers are bound inside the
process that consumes; the API has no consumer, so those series are absent
rather than reported as zeroes. Both report the pipeline's own counters and the
job-duration histogram. The only metric label this service defines is
`category`, drawn from a closed vocabulary of failure codes; a code outside it
is counted as `other`, so nothing a producer sends can widen the label set.

**Queue age is the platform's number.** There is no queue-age gauge here: real
SQS publishes `ApproximateAgeOfOldestMessage` on the queue itself, continuously
and whether or not a worker is running. Alarm on that attribute. It is a
property of the deployment's own queue and cannot be exercised against the test
stack — **LocalStack 3.0 does not implement it** (measured: it answers
`InvalidAttributeName`), so a green local alarm proves nothing.

**Prometheus is deferred.** Both processes expose a scrape endpoint, but whether
to stand up Prometheus in the deployment is an open decision. The AWS-native
substitute is CloudWatch Logs metric filters over the structured JSON records
every process writes: the `dlq_events` line, the failure categories and the
per-stage records are all fields in that JSON, not prose.

## Limitations

Said out loud, because a reader deploying this should know them:

- **The Events producer and consumer do not exist.** The queue contract is
  documented in `docs/contracts.md` and asserted by `tests/unit/test_contracts.py`
  against the fixtures; it has never been round-tripped with the service on the
  other end.
- **The match threshold ships as a placeholder.** 0.078 is a development value
  chosen to sit below the distances this repository can measure. It is not a
  calibration, and this service has never been run against real evaluation data.
- **The redrive policy is deployment-owned.** A deployment without it gets a
  worker that retries forever, never dead-letters anything, and reports none of
  that — see "Retries" above.
- **A result can be duplicated, and a job can end with no result at all.** SQS
  is at-least-once in both directions: Events must tolerate a repeated result,
  and a job that dies in the DLQ un-published leaves Events waiting, which is
  why that needs an alarm on the queue and a timeout on the reader.
