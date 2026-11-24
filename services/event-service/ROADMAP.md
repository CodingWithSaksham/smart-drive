# event-service roadmap

Where this service stands against the tracker issues (#28–#48 for Events, #10–#15 for the CV side),
and what is deliberately left to other work.

The contract this service is built against is
**`services/face-recognition/docs/contracts.md`** — two SQS queues carrying four messages, all fields
required, unknown fields refused, `message_type` naming which of the four a body is, `schema_version`
`"1.0"`. Both ends of it are implemented now: this service consumes the results queue, and the peer it
was written for produces the results.

## Status

Legend: **done** = implemented and covered by a test that fails if the behaviour is removed ·
**partial** = some of the acceptance criteria met · **todo** = not started.

| # | Title | Status | Where it stands |
|---|---|---|---|
| 28 | Define processing and result contracts | **done** | `internal/contract` — job, result and presence decoded, the four-name vocabulary enforced, and the peer's own 21 fixtures asserted |
| 29 | Publish photo-processing jobs to SQS | **done** | published on confirmation, after the object exists and the row is committed; a failed publish leaves the photo `uploaded` for the reconciler |
| 30 | Consume face-matching results from SQS | **done** | `internal/queue` long-polls the results queue and hands on whichever of its two types a body declared; `ApplyResult` correlates, cross-checks and persists, and `ApplyPresence` adds the scan's match without claiming the ledger or moving the photo |
| 31 | Store event photos in private B2 | **done** | `internal/storage`; private objects, presigned direct upload, nothing proxied through the API |
| 32 | Reliable photo-ingestion state transitions | **done** | `models.PhotoStatus` + `CanTransitionTo`; every move also guarded in the `UPDATE`, so a concurrent writer cannot drive an illegal one |
| 33 | Make photo-job publication idempotent | **done** | `job_key = evt:<event_id>/photo:<photo_id>`, stable across retries; the peer acknowledges a key it has already recorded |
| 34 | Track processing status per photo | **done** | status, transition rules, timestamps, and the status on every photo a listing returns |
| 35 | Associate multiple face matches with a photo | **done** | unique `(photo_id, user_id)`, zero-or-many rows per photo, and `source`, which scopes replace-on-reprocess to the rows a result wrote |
| 36 | Validate event and photo ownership before accepting results | **partial** | HTTP write authorization is implemented; result correlation will resolve photos through Events-owned rows only |
| 37 | Handle duplicate and out-of-order results | **done** | the ledger advances only for a newer `processed_at`, so a duplicate is a no-op and a replay cannot roll a photo back |
| 38 | Configure SQS retry, visibility and dead-letter behaviour | **done** | `SQS_*` settings; the redrive maximum is read from the queue itself, and the LocalStack init script creates the dead-letter queues |
| 39 | Secure access to event-photo object references | **done** | private objects behind short-lived presigned GETs, and no credentials or URLs in any message. There is no bucket allow-list: every read acts on the one bucket this service is configured with, and no bucket name arrives from outside it |
| 40 | Add APIs for event photo upload and listing | **done** | the routes in `README.md`, with the role rule enforced in the route table and covered by tests |
| 41 | Validate uploaded image type, size and limits | **done** | a signed `Content-Length` bounds the body before it lands, the stored size and its magic bytes are checked after, and a refused upload is deleted |
| 42 | Clean up event-photo objects on deletion | **done** | rows cascade; objects are deleted best-effort so a storage failure cannot resurrect an event |
| 43 | Add event-photo processing observability | **partial** | request ids on every access log line, a single JSON error contract, liveness split from readiness, a readiness check that reports an empty key set, and a log line per publish, per applied result and per dead-letter event; counters and queue-depth metrics still to come |
| 44 | Integration tests for B2 uploads and SQS jobs | **partial** | the JWKS cache is covered against a real Redis under the compose test profile; storage and queue integration tests are still to come |
| 45 | Integration tests for result consumption | **partial** | the applier is covered by unit tests over fakes, including duplicate, stale and out-of-order deliveries; a test against real SQS and Postgres is still to come |
| 46 | Document local development and queue setup | **done** | `README.md` (routes, who may do what, upload flow, formats, the `/etc/hosts` entry presigned URLs need), `.env.example`, and a LocalStack init script that creates the bucket and the queues with their dead-letter queues |
| 47 | Reconciliation for photos stuck before or during processing | **done** | a bounded sweeper republishes photos left `uploaded`; it verifies the object still exists and marks failed rather than queueing work that cannot fetch. It deliberately does not sweep `queued`: a queued photo whose result was lost cannot be recovered by republishing, because the peer acknowledges a job key it has already recorded |
| 48 | Define deletion and retention policy | **partial** | delete semantics implemented; a time-based retention policy is a product decision nobody has made yet |

## Deliberate deviations

- **No `processing` status.** The lifecycle is `pending → uploaded → queued → completed | failed`.
  Nothing on this side of the wire can observe a worker picking a job up, so a status nothing can set
  would be a lie the API tells. The peer reached the same conclusion and keeps its own `processing`
  row state off the wire.
- **`photo_count` is computed, not stored.** A denormalised counter has to be kept true by every
  writer, cascade and retry; one that drifts is worse than none, because the API reports a smaller
  number with full confidence.
- **Results arrive by long poll, not a webhook.** SQS is pull-only; it has no push mode. The
  alternatives (SNS→HTTPS, EventBridge Pipes) all need the peer to change or add a publicly reachable
  endpoint, and SNS delivers at-least-once too, so none of them remove the idempotency work. A 20s
  long poll returns the instant a message lands, so latency is already immediate.
- **Presigned PUT, not POST.** Backblaze B2 lists browser uploads to a presigned
  POST as unsupported, and B2 is where this runs in production. A PUT carries no
  policy document, so the size bound is a signed `Content-Length` — which is why
  the batch request declares a size per photo — and the object's real size is
  checked again once it lands.
- **A conditional upsert, not a seen-this-key check, dedupes results.** A reprocessed photo keeps the
  same `job_key` by design, so "have I seen this key" would refuse exactly the result that should be
  applied. The ledger advances only when `processed_at` is newer, which handles duplicates, replays
  and genuine reprocesses with one rule.
- **Upload dedup is by full-object hash, declared by the client.** A SHA of the first 100 bytes — the
  original design — is mostly SOI, JFIF and the head of EXIF, so it is near-identical across photos
  from one camera: it would miss real duplicates and collide unrelated photos. The client sends the
  base64 SHA-256 of the whole file with each upload request, and `photos` carries a partial unique
  index on `(event_id, content_sha256)` that ignores failed rows, so the same bytes can be retried
  after a failure. `RequestUploads` looks the batch's hashes up once: a pending row is re-linked
  with fresh URLs, a row past the upload is reported as a duplicate, and an insert that loses a race
  to the index is a 409. The hash is the client's claim until `/complete`, which streams the stored
  object through SHA-256 and fails the photo as `hash_mismatch` if the bytes differ, so a stored hash
  is always the real one.

## Outside this service

### The frontend's conversion contract

The service accepts **JPEG, PNG, WebP and GIF** and refuses everything else at the upload URL,
because a format has to be readable by **both** the browser that displays the photo and the CV peer
that decodes it. Neither of those is true for the rest:

| Format | Browser renders | Peer decodes | So the client must |
|---|---|---|---|
| JPEG, PNG, WebP, GIF | yes | yes | send as-is |
| HEIC / HEIF (iPhone default) | Safari only | **no** — no `pillow-heif`, and `cv2` cannot either | **convert to JPEG/WebP** |
| AVIF | yes | **no** — needs `pillow-avif-plugin` | **convert** |
| TIFF | **no browser renders TIFF** | yes | **convert** |
| BMP | yes | yes | **convert** — uncompressed, so it inflates storage and egress |
| RAW (CR2, NEF, ARW, DNG, ORF, RW2) | no | no — needs libraw | **never send**; refused |

Converting in the browser is also the cheapest place to do it. Server-side transcoding would mean the
peer downloads the original, writes a rendition, and the browser then downloads the rendition — a
second full-size egress pass and a second stored object. Converting at the edge leaves exactly one
full-size object, fetched once.

**The client should also upload a downscaled thumbnail** alongside each photo: declare
`thumbnail_size_bytes` in the upload batch, PUT the downscaled bytes to the `thumbnail` URL it comes
back with, and the service records it when the upload is confirmed. A 50-photo grid at full size is
roughly 250 MB; at thumbnail size it is roughly 4 MB. That is the single largest browser-egress lever
available, and it is optional — a photo with no thumbnail is complete and lists against its original.

The key is derived from the photo's ids rather than supplied, for the same reason the original's is:
a key a client chooses is what lets one upload overwrite another photo's object.

### CV-side work (#10–#15)

All of it lives in `services/face-recognition`, which is on another branch. Two things this service
depends on:

- Results must carry **`distance`** and never `confidence`. They rank in opposite directions, and the
  peer's own parser refuses a field named `confidence` for that reason.
- The peer has an `auth_enabled` development bypass of the same shape as the `TESTING` token bypass
  this branch deleted. If it is still there, it deserves the same treatment.

If server-side transcoding is ever preferred over the browser step, **it belongs in the peer** — it
already holds the decoded raster, and its `pillow` + `cv2` stack is the only one of the two services
that can decode a HEIC at all.

### Infrastructure

- **Put Cloudflare in front of B2.** Backblaze's Bandwidth Alliance makes B2→Cloudflare egress free,
  and Cloudflare caches, so repeat views cost nothing. A DNS change rather than code, and the largest
  cost lever available.
- **Regenerate the dev key pair.** `services/auth-service/tests/fixtures/rsa/private.pem` is the
  private half of the sample JWKS this branch deleted, and it is committed. The trust anchor is gone,
  but the key is in git history permanently, so any deployment that ever used it needs rotation.

## Schema change — read before deploying

The schema is built by goose migrations (`migrations/`, applied at startup), not by `AutoMigrate`; the
`create-migration` skill covers adding one. The baseline starts from the `photos` schema, so a database
that still has the earlier `uploads` table and a string-keyed `photo_faces` (`photo_name`, not a UUID
`photo_id`) is not renamed or re-keyed by starting the service.

On a development database with no data worth keeping:

```sql
DROP TABLE IF EXISTS photo_faces, uploads, photos, events, processed_results CASCADE;
```

Then start the service and let the migrations build the current schema.

**Anywhere with data to keep needs a hand-written migration** — the column rename, the
`confidence`→`distance` change (and the inversion of meaning that comes with it) and the backfill of
`photo_id` from `photo_name` are not derivable mechanically. This has not been written, because no
such database exists yet.
