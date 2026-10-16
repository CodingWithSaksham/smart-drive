# event-service

Owns events, the photos uploaded to them, and the face matches found in those photos. It is one half
of the photo pipeline; a separate face-recognition service does the detection, embedding and matching.

**The boundary.** This service owns event and photo metadata, object references and match results. The
CV service owns embeddings and inference. Neither reads the other's database. Between them, two SQS
queues carry **four** messages — a `job` and a `scan_request` on the job queue, a `result` and a
`presence` on the results queue — specified in `services/face-recognition/docs/contracts.md`, and
this document does not restate that contract: the four names, which queue each rides and every
field's rules all live there. Every body declares which of the four it is in a required
`message_type`, so it is read as the type it declares rather than as whichever shape it resembles.
The `scan_request` is the one that never reaches this service: it is the message the peer's API
enqueues for the peer's own worker.

A match can arrive from two directions now. A **result** reports a photo the forward pipeline has just
processed; a **presence** reports a user the peer's retroactive scan found in a photo that was
processed before they registered. The second is applied differently, and that difference is the
design.

## A retroactive match

A user who registers *after* an event still sees that event's photographs. The peer scans the faces
stored from completed jobs and publishes a `presence` naming the user it found, the photograph they
were found in and the distance between the two; this service adds that match to the photo the message
names.

**It moves no status.** The write adds one row and stops there: no transition, no completion. A photo
the forward path failed stays failed, and one still in flight simply gains a row.

**It never enters the ledger.** `processed_results` is keyed on `job_key` and a presence answers no
job, so there is no key under which it could honestly be claimed — and an invented one is worse
than none, because that row is what the ledger's staleness guard then argues with. The delivery that
pays for it is a real result's: a result whose key a presence had claimed reads as a stale duplicate
and is acknowledged without being applied, so the photo's actual outcome would disappear with no
error anywhere.

**It is additive.** The write is an upsert on `(photo_id, user_id)`, the identity of a match, so an
at-least-once delivery applies the same presence twice and corrects the distance rather than adding a
second row for the pair; no other row of the photo is touched. The forward path cannot undo it either,
because `photo_faces.source` records which path wrote a row and `ReplaceMatches` deletes only the rows
whose source is `'result'`. A result produced before the registration cannot name that user at all, so
a delete over every row of the photo would silently remove a match that result never had the
information to report — and the scan has already run, so nothing would put it back.

**A presence can never be withdrawn.** Nothing revises or removes a `source = 'presence'` row — not a
reprocess, not a later result, not a rerun of the scan. The only thing that takes such a row away is
deleting the photo it belongs to, which takes everything that photo held with it. That is the price of
a row the forward path cannot erase, and a deployment should know it before the scan is turned on: a
false accept is permanent until someone deletes it by hand.

## How a photo gets processed

```
browser                     event-service                  object storage        CV service
   │                             │                              │                    │
   ├─ POST /:id/uploads ────────►│  create rows (pending)       │                    │
   │  {"photos":[{"size_bytes"}]}│  sign one PUT per photo ────►│                    │
   │◄── {url, method, headers} ──┤                              │                    │
   │                             │                              │                    │
   ├─ PUT bytes ─────────────────┼─────────────────────────────►│                    │
   │                             │                              │                    │
   ├─ POST /photos/:pid/complete ►│  HEAD for size,             │                    │
   │                             │  ranged GET for magic bytes ►│                    │
   │                             │  pending → uploaded          │                    │
   │                             │  publish job ────────────────┼───────────────────►│
   │                             │                              │  fetch, detect,    │
   │                             │                              │◄── match ──────────┤
   │                             │◄── result ───────────────────┼────────────────────┤
   │                             │  upsert matches, → completed │                    │
   ├─ GET /photos?mine=true ────►│                              │                    │
   │◄── only your photos ────────┤                              │                    │
```

Uploads never pass through this service: the browser sends the bytes straight to storage, because
proxying them would bill every byte twice and make the API the bandwidth bottleneck.

A **reconciler** sweeps photos left `uploaded` by a publish that failed, checking the object is
still there before republishing the same job key. It deliberately does not sweep `queued`: a queued
photo whose result was lost cannot be recovered by republishing, because the peer acknowledges a job
key it has already recorded.

**Still outstanding:** queue-depth and processing counters, and integration tests against LocalStack
for the storage and queue paths. `ROADMAP.md` tracks both.

## Routes

All are behind `Authorization: Bearer <token>`, where the token is one auth-service issued — the two
probes excepted. The paths below are relative to `/api/events/v1`: the service serves this API under
`/v1`, and Caddy publishes it under `/api/events`, stripping that prefix on the way through, so the
same routes answer at `/v1/...` on the port itself. The two probes sit at the service's root and are
published at `/api/events/healthz` and `/api/events/health`.

| Method | Path | Who | What |
|---|---|---|---|
| POST | `/` | **admin** | create an event; the caller is recorded as its owner |
| GET | `/` | authenticated | list events, newest first (`?limit`, `?offset`) — an admin sees all of them, a user only the ones they appear in |
| GET | `/:eventID` | authenticated | one event, on the same terms |
| DELETE | `/:eventID` | **admin** | delete any event, its photos and their objects |
| POST | `/:eventID/uploads` | **admin** | create a batch of photos in any event and return one presigned upload each |
| POST | `/:eventID/photos/:photoID/complete` | **admin** | confirm an upload landed and passed the format gate |
| GET | `/:eventID/photos` | authenticated | list photos — an admin sees all of them, a user only their own; `?mine=true` narrows anyone to their own |
| GET | `/:eventID/photos/stale` | **admin** | photos changed since a cursor, for progress polling |
| GET | `/healthz` | none | liveness: is the process serving, checked against nothing else |
| GET | `/health` | none | readiness: database, Redis and a populated key set |

### Who may do what

Both kinds of caller below are authenticated. The difference is the `role` claim in the access token,
which is either `admin` or `user`, and it is the whole of the difference.

**That claim is not issued yet.** It and this enforcement are one contract shipping from two services,
and the half that writes it belongs to auth-service's RBAC work, which is on an unmerged branch. Until
it lands, no token carries a role, every caller reads as an ordinary user, and the four writes below
answer **403** — correctly, because nothing has said anyone is an administrator, and uselessly, until
the other half arrives. Nothing here is relaxed to cover the gap: reading a missing role as
administrative would hand this service's only authorization boundary to every signed-in account.

An **admin** creates events and manages every one of them — adding photos, confirming uploads,
deleting — whether or not they created it. An ordinary **user** is read-only.

What a user may *read* is narrower than the catalogue. A user is shown the events they appear in, an
event becoming visible to them when it holds a photo their face was matched in, and within one they
are shown only their own photos. An admin is shown everything. `?mine=true` narrows an admin to their
own photos as well; a user is scoped to their own whichever way that parameter is set, because the
alternative to that scope is every photo anybody uploaded. Nothing in a response says who else is in
a photo.

A caller naming an event they may not see gets **404**, not 403 — "no such event" and "not one you
appear in" are answered identically, since confirming that an event exists but is not yours is itself
a disclosure. A write attempted by an ordinary user gets **403**, which says only that they are not an
administrator and nothing about any event.

Anything in that claim that is not exactly `admin` — absent, unrecognised, or a value from some later
version — reads as an ordinary user. Failing closed costs an administrator one refusal; failing open
costs the platform its only authorization boundary.

### Requesting uploads

```jsonc
// POST /api/events/v1/{eventID}/uploads
{"photos": [
  {"size_bytes": 5242880},
  {"size_bytes": 4194304, "thumbnail_size_bytes": 81920}
]}
```

One entry per photo. **The size is required** because the upload is a presigned PUT: Backblaze B2 does
not support browser uploads to a presigned POST, and a PUT carries no policy document, so the content
length is signed into the URL instead — it is the only bound enforced before the bytes land. The size
is checked again against the object that actually arrives.

The response carries one `{photo_id, object_key, upload:{url, method, headers}}` per photo — plus a
`thumbnail` and `thumbnail_key` for any photo that declared a thumbnail size. Send the bytes with
exactly that method and those headers; they are part of the signature.

`thumbnail_size_bytes` is optional and is the client's call: it already holds a decoded image after
converting a HEIC, so a downscaled copy is nearly free to produce there and it is what keeps a grid
view from downloading full-size photos. A photo without one is complete and lists against its
original. The thumbnail's key is derived from the photo's ids, never supplied — a key a client picks
is what lets one upload overwrite another photo's object.

### Polling for progress

```
GET /api/events/v1/{eventID}/photos/stale?since=<RFC3339>&after=<photo_id>&limit=<n>
```

The cursor is a **pair** and both halves matter: a batch is inserted in one statement and every row
of it carries the same timestamp, so a time alone cannot say where one page ended — and an id alone,
against an unchanged `since`, would re-serve every row whose timestamp is later. Page by sending back
the previous response's `next_since` as `since` and its `next_after` as `after`. An absent `after` is
the first poll; `since` defaults to a few minutes back when omitted.

### Accepted formats

JPEG, PNG, WebP and GIF — decided by sniffing the **stored bytes**, not by filename or `Content-Type`.
The set is "what the browser can display *and* the CV service can decode"; HEIC, AVIF, TIFF and BMP are
converted client-side before upload, and RAW is refused. `ROADMAP.md` explains why, and what the
frontend has to do.

## Local development

```bash
make up                       # postgres, redis, event-service-localstack, and this service
```

Add `127.0.0.1 event-service-localstack` to `/etc/hosts`. Presigned URLs are handed to the **browser**,
so the host in them has to resolve from your machine and not only from inside the compose network —
the same trick the Caddyfile asks for with `api.smartdrive.app`. Without it, uploads fail with a DNS
error that points at nothing. The service name is scoped because a compose name is global in its
project and `face-recognition`'s test stack already claims `localstack`.

LocalStack stands in for Backblaze B2 and SQS. `localstack/init-aws.sh` creates the photos bucket and
the job/results queues with their dead-letter queues, so a fresh stack has somewhere to upload to.

The image is pinned to the **4.x** line deliberately. LocalStack consolidated its two images into one
on 2026-03-23 and now requires `LOCALSTACK_AUTH_TOKEN` to start — including in CI — with releases
after that using calendar versions. `4` resolves to the last release that starts without a token.
Bumping to `latest`, `stable` or any `2026.x` tag means passing a token in, or the container exits at
startup and every presigned URL points at nothing.

Copy `.env.example` to `.env` for the full variable list. Five are required and the service refuses
to start without them: `DATABASE_URL`, `JWKS_URL`, `B2_BUCKET`,
`SQS_JOB_QUEUE_URL` and `SQS_RESULTS_QUEUE_URL`.

### Schema

`AutoMigrate` in `internal/database/postgres.go` **is** the schema history — there are no migration
files. It cannot rename a column or drop a table, so a database created by an earlier revision is not
migrated by starting the service. `ROADMAP.md` has the reset and what a database with real data would
need.

## Tests

```bash
cd services/event-service && go test ./... -race -count=1 -p 1
```

`-p 1` runs one package at a time, and with `DATABASE_URL` set it is not optional: `cmd/api`,
`tests/integration` and `tests/smoke` all open that database and all `AutoMigrate` it, so two packages
starting together race on the same `CREATE` and the loser dies on `pg_type_typname_nsp_index` —
intermittently, which is worse than slow. Without `DATABASE_URL` the integration and smoke tests skip
and the flag only costs time.

The compose test profile carries the flag itself. `make test-go SERVICE=event-service` runs the same
suite on the host without it and offers no way to add one, so with `DATABASE_URL` set use the command
above. Leaving `-p 1` out of the target is deliberate: it would serialise the packages of every service
`make test-go` covers, and this is the only service whose suite opens one database from more than one
package.

### Where the tests live

Each package's tests sit beside it, in the folder of the thing they test. `internal/app` is where the
wiring lives, because a `main` package cannot be imported and so nothing outside `cmd/api` could
assert which routes exist or in what order the middleware runs.

`internal/testutil` holds the hand-written fakes — one copy, shared, because the handler tests and the
service tests both build a service over them and a copy in each would only ever have to agree with
itself. Every fake implements a contract from `internal/interfaces`, and the compile-time assertions
beside them are what keep a fake honest when one of those contracts grows a method.

`tests/smoke` runs the service as a service, in three tiers by what they need behind them. Each tier
skips when its dependencies are absent, so a bare `go test ./...` runs the first and the compose test
profile runs all three:

| Tier | Needs | What it proves |
|---|---|---|
| wiring | nothing | the route table is the one in [Routes](#routes), `/v1` is behind the verifier, and a preflight is answered before it |
| probes | Postgres, Redis, and the boot's five variables | readiness is reached, and the key set loads from a real endpoint |
| golden | + a running LocalStack | an upload is signed, lands, is confirmed, and lists — through real storage and a real queue |

The probes tier needs the same five variables the service refuses to start without — see
[Local development](#local-development) — but not the services behind them. `B2_BUCKET` and the two
queue URLs are names, not dependencies: nothing under `/healthz` or `/health` reads a bucket or
publishes a job, so the probes tier runs against a real Postgres and Redis with no LocalStack
anywhere. The golden tier is the one that needs somewhere for those names to point.

Stdlib `testing` only — table-driven, with hand-written fakes that implement the `internal/interfaces`
contracts. There is no mocking framework, and new tests should not add one.

The contract fixtures under `tests/testdata/contract/` are copied from
`services/face-recognition/schemas/fixtures/`, which is their source of truth. The Python suite and
this one assert the same bytes, so a contract change that lands on one side and not the other fails
here rather than in production.
