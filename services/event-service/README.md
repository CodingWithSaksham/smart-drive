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

The same reconciler fails photos left `pending` for 24 hours with `upload_abandoned` and deletes the
original and thumbnail keys. If `UPLOAD_URL_TTL` plus an hour is longer, it waits that long instead,
so no URL outlives the sweep. The claim is `UPDATE … WHERE status = 'pending' AND updated_at <
cutoff`, and relinking a pending hash through `/uploads` touches `updated_at`. So a client that was
just handed URLs for the row wins over a sweep that listed it a moment earlier. If the sweep claimed
the row first, the relink answers 409 `upload_conflict`, and the retry gets a fresh row.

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
| GET | `/` | authenticated | list events, newest first (`?limit`, `?offset`, `?q`) — an admin sees all of them, a user only the ones they appear in. `q` is a case-insensitive substring match on the name (`%` and `_` are literal; at most 200 bytes, else 400), and `total` counts the filtered set |
| GET | `/limits` | **admin** | the upload limits (`max_upload_bytes`, `max_upload_batch`) the admin page checks files against |
| GET | `/:eventID` | authenticated | one event, on the same terms |
| DELETE | `/:eventID` | **admin** | delete any event, its photos and their objects |
| POST | `/:eventID/uploads` | **admin** | create a batch of photos in any event and return one presigned upload each |
| POST | `/:eventID/photos/:photoID/complete` | **admin** | confirm an upload landed and passed the format gate |
| POST | `/:eventID/cover` | **admin** | return one presigned upload for the event's cover image |
| POST | `/:eventID/cover/complete` | **admin** | confirm the cover landed and passed the format gate, and record it on the event |
| GET | `/:eventID/photos` | authenticated | list photos — an admin sees all of them, a user only their own; `?mine=true` narrows anyone to their own |
| GET | `/:eventID/photos/stale` | **admin** | photos changed since a cursor, for progress polling |
| GET | `/healthz` | none | liveness: is the process serving, checked against nothing else |
| GET | `/health` | none | readiness: database, Redis and a populated key set |

### Who may do what

Both kinds of caller below are authenticated. The difference is the `role` claim in the access token,
which is either `admin` or `user`, and it is the whole of the difference.

**That claim is not issued yet.** It and this enforcement are one contract shipping from two services,
and the half that writes it belongs to auth-service's RBAC work, which is on an unmerged branch. Until
it lands, no token carries a role, every caller reads as an ordinary user, and the six writes below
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
  {"size_bytes": 5242880, "sha256": "<base64 SHA-256 of the file>"},
  {"size_bytes": 4194304, "sha256": "<...>", "thumbnail_size_bytes": 81920}
]}
```

One entry per photo. **The size is required** because the upload is a presigned PUT: Backblaze B2 does
not support browser uploads to a presigned POST, and a PUT carries no policy document, so the content
length is signed into the URL instead — it is the only bound enforced before the bytes land. The size
is checked again against the object that actually arrives.

The response is `{batch_id, event_id, expires_in_seconds, uploads}`, where `expires_in_seconds` is how long the presigned URLs stay valid, and `uploads` is index-aligned with the request. A
new photo gets `{photo_id, object_key, upload:{url, method, headers}}` — plus a `thumbnail` and
`thumbnail_key` if it declared a thumbnail size. Send the bytes with exactly that method and those
headers; they are part of the signature.

**`sha256` is required**: the standard base64 of the SHA-256 of the original's bytes (32 bytes, one
spelling), distinct within the batch. The event keeps one photo per hash, enforced by a unique index
that does not count failed photos. A hash the event already holds is therefore not created again:

- still `pending` (a batch whose upload never landed): the same shape as a new photo, with the
  **existing** `photo_id` and fresh upload URLs;
- already `uploaded`, `queued` or `completed`: `{photo_id, "duplicate": true, "status": "..."}` with
  no `upload` — there is nothing to send;
- previously `failed`: treated as new.

`/complete` re-hashes the stored object and answers **422** `upload_rejected` with reason
`hash_mismatch` if it is not the declared one; the photo is failed and its objects deleted, and
re-requesting the same file gets a fresh row.

**Storage-verified hash.** With `UPLOAD_CHECKSUM_SIGNING=true` (default `false`), a new photo's upload
link is signed with `x-amz-checksum-sha256`, returned in `headers` like every other signed header.
Storage then refuses any other bytes at the PUT, and `/complete` skips the whole-object download for
that row. Its size and format checks still run. Thumbnails are never signed. Covers always are,
whatever this setting says.

Tested against Backblaze B2 on 2026-11-18 (region `eu-central-003`, s3 SDK v1.114.3, 1 MB objects):
matching bytes answered 200; one flipped byte answered 400 `BadDigest` and stored no object; the link
signed exactly `content-length`, `host` and `x-amz-checksum-sha256`. Objects near `MAX_IMAGE_SIZE_MB`
were not part of that test.

- **Before turning it on**, the bucket's CORS rule must allow the `x-amz-checksum-sha256` request
  header, or every browser PUT fails at the preflight. Cover uploads need that rule with the setting
  off too.
- **The setting gates new rows only.** Whether a row is signed is recorded once, in
  `photos.checksum_signed`, when the row is created. A relink of a pending row follows that column
  whatever the setting says, so turning the setting off never issues an unsigned link for a row
  `/complete` will not re-hash.
- **Backing out.** Turn the setting off first. If signed rows still pending then fail at the PUT, run
  `UPDATE photos SET checksum_signed = false WHERE status = 'pending'`; those rows are re-hashed at
  `/complete` instead. In that order, so no new signed row is created after the update.

If two requests store the same content at once, the loser is answered **409** `upload_conflict`;
ask again and the first one's row is what comes back.

`thumbnail_size_bytes` is optional and is the client's call: it already holds a decoded image after
converting a HEIC, so a downscaled copy is nearly free to produce there and it is what keeps a grid
view from downloading full-size photos. A photo without one is complete and lists against its
original. The thumbnail's key is derived from the photo's ids, never supplied — a key a client picks
is what lets one upload overwrite another photo's object.

### Event covers

```jsonc
// POST /api/events/v1/{eventID}/cover
{"size_bytes": 5242880, "sha256": "<standard base64 of the SHA-256>"}
// 200
{"upload_id": "<uuid>", "upload": {"url": "...", "method": "PUT", "headers": {"...": "..."}}}

// POST /api/events/v1/{eventID}/cover/complete
{"upload_id": "<uuid>"}
// 200: the event, including cover_url
```

Every upload has its own key, `events/<event_id>/covers/<upload_id>.jpg`, and a key is never reused.
Viewers keep the current cover until a new one is confirmed, and an upload that is never confirmed is
never shown. The hash is always signed into the link, so storage refuses any other bytes at the PUT.

**400** `invalid_cover` answers a size outside 1 to the maximum upload size, a hash that is not the
canonical 44-character base64 of 32 bytes, or a missing or malformed `upload_id`. **404**
`event_not_found` answers an unknown event. Confirming an upload that is already the cover answers
**200** and changes nothing, so a retry is safe. When two uploads are confirmed at once, the last to
commit is the cover.

A cover passes the same gate as a photo, and a refusal is **422** `upload_rejected` with the reason in
`message`:

- `not_uploaded`: this event has no unexpired upload with that id, or nothing has landed yet. In the
  second case the same link can be retried.
- `too_large` or `unsupported_format`: the upload is refused and the previous cover, if any, stays in
  place.

`GET /` and `GET /:eventID` add a short-lived signed `cover_url` to each event that has a cover, and
omit the field otherwise. Anyone who can see the event can see its cover, whoever is in the picture.

`cover_objects` names every cover object no event is serving. The reconciler removes up to 100 due
objects per tick. A rejected or abandoned upload falls due ten minutes after its link expires. Replacing
a cover or deleting its event starts a new wait of the link's lifetime plus ten minutes, so a link that
is still valid cannot write the object back after it is gone. Deleting an event also tries to delete its
live cover from storage straight away. A delete that fails is tried again 30 minutes later. Rows are
taken in order of their retry time, or of `delete_after` for a row that has not failed.

One limit remains: the bucket's CORS rule must
allow `x-amz-checksum-sha256`, or browser cover uploads fail at the preflight.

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
docker compose -p smartdrive -f services/event-service/docker-compose.yml up -d
# postgres, redis, event-service-localstack, and this service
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

`B2_PUBLIC_ENDPOINT_URL` is optional and for development: presigned upload and download URLs are
signed for it instead of `B2_ENDPOINT_URL`, because the browser sends them and cannot resolve
LocalStack's compose-internal name (compose sets it to `http://localhost:4566`). Leave it empty in
production.

### Schema

The schema history is the goose SQL files in `migrations/`, embedded in the binary and applied on
boot by `database.Migrate` (called from `NewPostgresDB`) under a Postgres session advisory lock, so
replicas starting together take turns. Each change is the next numbered file,
`000NN_<snake_name>.sql`, with `-- +goose Up` and `-- +goose Down` sections.

`00001_baseline.sql` is what `AutoMigrate` used to build, written with `IF NOT EXISTS` throughout, so
a database `AutoMigrate` created adopts it without change. The GORM tags on the models still have to
agree with the files: `TestTheModelsMatchTheMigrations` runs `AutoMigrate` over a migrated schema and
fails on any `CREATE` or `ALTER` it would issue.

## Tests

```bash
cd services/event-service && go test ./... -race -count=1 -p 1
```

`-p 1` runs one package at a time, and with `DATABASE_URL` set keep it: `cmd/api`,
`tests/integration` and `tests/smoke` all open and migrate that one database. The advisory lock now
serialises the migrations themselves, but the suite has only been verified with the flag. Without
`DATABASE_URL` the integration and smoke tests skip and the flag only costs time.

The migration tests in `tests/integration/migrate_test.go` each build a throwaway schema of their own
and drop it after, never `public`: the compose test profile points at the dev `smartdrive` database.

The compose test profile carries the flag itself. A host run has to pass it too, which is why the
command above carries it: this is the only service whose suite opens one database from more than one
package, so the flag belongs here rather than in every service's command.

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

`TestTheStoreEnforcesASignedChecksum` sits outside the tiers. It boots nothing and needs only
`B2_ENDPOINT_URL` and `B2_BUCKET`, then puts matching and altered bytes through whichever store those
name, using `B2_ACCESS_KEY_ID` and `B2_SECRET_ACCESS_KEY` if they are set.

Stdlib `testing` only — table-driven, with hand-written fakes that implement the `internal/interfaces`
contracts. There is no mocking framework, and new tests should not add one.

The contract fixtures under `tests/testdata/contract/` are copied from
`services/face-recognition/schemas/fixtures/`, which is their source of truth. The Python suite and
this one assert the same bytes, so a contract change that lands on one side and not the other fails
here rather than in production.
