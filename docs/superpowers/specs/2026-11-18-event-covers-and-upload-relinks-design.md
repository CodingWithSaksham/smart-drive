# Design: event covers, fresh upload links, checksum-verified uploads (deferred)

Design only. Nothing here is built. It is what a later session plans from. It follows the
2026-11-18 frontend/backend gaps round (`2026-11-18-frontend-backend-gaps-design.md`), which shipped
upload dedup by browser SHA-256, server re-verification of that hash at `/complete`, face
registration and the Caddy cleanup.

Paths are relative to `services/event-service/` unless they say otherwise. The three sections are
independent and can ship in any order.

| # | Work | Size | Blocked on |
|---|------|------|------------|
| 1 | Event cover routes + `cover_url` | medium, backend + a small frontend change | nothing |
| 2 | Retry a PUT after the link expired | small, frontend only | nothing for the elapsed-time trigger; the status trigger is an optimisation that needs spike step 5 |
| 3 | Storage-verified hash (option B) | small code, gated by a spike | real B2 credentials |

---

## 1. Event covers

### Intent

The Events grid and the admin event page want one cover image per event. Nothing stores one, and
"the first photo" would leak photos a user does not appear in. The admin picks the cover on
purpose.

This section **refines request #1 in `docs/frontend-backend-requests.md`**. Where the two conflict,
this one wins.

### Design in one paragraph

Every upload gets its own key, `events/<event_id>/covers/<upload_id>.jpg`, with a server-generated
`upload_id`. A key is never reused, so a link can only ever write its own object. A new table,
`cover_objects`, names every cover object no event is serving: pending uploads, rejected uploads and
replaced covers. `/cover/complete` promotes one upload in a single transaction. Objects are removed
only by a sweep in the reconciler loop, once their row says they are due.

### Routes and JSON

Both behind `middleware.RequireAdmin()`. Errors go through `mapServiceError`.

```text
POST /v1/:eventID/cover
  body  {"size_bytes": n, "sha256": "<standard base64 of the SHA-256>"}
  200   {"upload_id": "<uuid>", "upload": {"url", "method", "headers"}}
  400   invalid_cover    a bad size, or a hash that is not the canonical base64 of 32 bytes
  404   event_not_found

POST /v1/:eventID/cover/complete
  body  {"upload_id": "<uuid>"}
  200   the Event, with cover_url
  400   invalid_cover    a missing or malformed upload_id
  404   event_not_found
  422   {"error": "upload_rejected", "message": "not_uploaded" | "too_large" | "unsupported_format"}

GET /v1/ and GET /v1/:eventID           each Event gains
  "cover_url": "<signed GET>"           omitted when the event has no cover
```

### Schema

`events.cover_bucket` and `events.cover_key` (migration `00003`) locate the live cover.
`migrations/00005_cover_objects.sql` adds:

```sql
CREATE TABLE cover_objects (
    id uuid PRIMARY KEY,            -- the upload_id, for a pending upload
    event_id uuid NOT NULL,
    bucket text NOT NULL,
    object_key text NOT NULL,
    delete_after timestamptz NOT NULL,
    retry_after timestamptz, -- added by 00006: when a failed delete may be tried again
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX idx_cover_objects_delete_after ON cover_objects (delete_after);
```

There is no foreign key to `events`, because a row has to outlive its event.

### Behaviour

**Request.** Require the event, validate, then insert the row with `delete_after` = database `now()` +
`UploadURLTTL` + 10 minutes, then presign the PUT. The SHA-256 is always signed in, whatever
`UPLOAD_CHECKSUM_SIGNING` says, so a link cannot write other bytes after `/cover/complete` has judged
them. A presign that fails leaves a row with no object, and the sweep removes it.

**Complete**, in this order:

1. Read the event (404 if gone). If `cover_key` is already this upload's key, return the event: this is a
   retry.
2. Find this event's unexpired row. None: read the event again, because a concurrent completion of this
   upload removes the row as it promotes it. If the upload is now live, return the event. Otherwise answer
   `not_uploaded`, which also answers another event's upload.
3. `Stat`. Missing object: `not_uploaded`, with the row untouched so the same link can be retried.
4. Too large or not an accepted image: give the row a new id and return the rejection. The upload can
   then never be confirmed, and the row keeps its `delete_after` because the link can still write the
   object until then. The current cover is untouched and nothing is deleted inline.
5. Valid: `PromoteCover`, described below.
6. Sign and return the event.

**`PromoteCover`** is one transaction. It locks the event row, so the last completion to commit wins. A
completion of the upload that is already live is a no-op. It then locks the upload's row and, with the
lock held, checks that it is unexpired. It sets the two cover columns, deletes the upload's row and, if the event had a
previous cover, inserts a row for the old object that falls due after the link lifetime
(`UploadURLTTL` plus ten minutes). An expired row answers `not_uploaded`.
A missing event answers `event_not_found` and leaves the row for the sweep.

**Clocks.** Every expiry is decided by the database. `PromoteCover` reads `clock_timestamp()`, not
`now()`, because `now()` is when its transaction began and it may have waited on the lock since. The
expiry is a separate query after the lock is won, because Postgres does not re-check a `WHERE` after
waiting on a lock whose holder wrote nothing.

**Sweep.** Each reconciler tick reads up to 100 due rows. For each row it takes the row's lock, which
waits out any promotion still holding it, and re-checks that the row is due. A row found due can never
be promoted afterwards. It then deletes the object and then the row. A missing object counts as deleted.
A storage failure keeps the row, sets `retry_after` to 30 minutes from now and does not stop the batch.
Retried rows queue by `retry_after`, so objects that keep failing cannot fill every batch, and
`delete_after` never moves, so a failure cannot make an upload confirmable again. Running twice or on two
instances is harmless, because keys are never reused.

As a safety guard, the sweep never deletes an object that is some event's live `cover_key`. It removes
only the stale row, since replacing the cover or deleting the event is what removes that object.

**Delete event.** The live cover goes with the event's other objects. `Delete` returns it from the
`DELETE` statement itself, so a completion that commits just before the delete is not missed. The same
statement adds a row for that cover, due after the link lifetime. Pending rows stay, and the sweep removes
their objects after their links expire, which also covers a PUT that lands after the event was deleted.

### Edge cases

- **Visibility** needs no new check. Viewers get `cover_url` only from List/Get, which `visibleTo()`
  already limits, and the only other response carrying it is the admin's `/cover/complete`. A user who can
  see the event sees its cover, even a cover photo of people other than that user.
- **The face pipeline never sees covers.** They are not `photos` rows and no job is queued.
- **Link expiry for display.** `cover_url` uses the same TTL as photo URLs, so the frontend re-fetches
  the list after the TTL.

### Known limits

- **The bucket's CORS rule must allow the `x-amz-checksum-sha256` request header**, even with
  `UPLOAD_CHECKSUM_SIGNING` off, or every browser cover upload fails at the preflight.
- **A replaced cover waits for the link lifetime before its first cleanup**, 25 minutes by default, so a
  link that is still valid cannot write it back after the sweep. A failed delete keeps it in storage until
  the retry 30 minutes later.

### Tests (stdlib `testing`, fakes in `internal/testutil`, no testify)

- Service and handler: request validation, the key shape, the checksum signed with the setting on and off,
  a replacement not served before it is confirmed, a rejection marking only its own row, retries, expired,
  unknown and foreign upload ids, and the sweep's failure handling and live-key guard.
- Integration (`tests/integration`, `-p 1`): migration `00005` up and down, the model guard, the promotion
  transaction, concurrent completions, expiry while waiting on the lock, and rows surviving `DeleteEvent`.

---

## 2. Fresh upload links

### Intent

A presigned PUT lives `UploadURLTTL` (15 minutes). A large selection (batches of `MAX_UPLOAD_BATCH`,
4 concurrent) or a slow connection can outlast a link, and the PUT then fails with an
expired-signature response. The photo row stays `pending`.

**The server side already exists.** `RequestUploads` re-presigns the existing row when the request
carries the hash of a `pending` photo, and the row keeps its id and its original batch id. So no
new route is needed. What is missing is the frontend noticing the failure and asking again.

### Change (frontend only, `frontend/src/admin/upload.ts`)

- **The trigger must not depend on reading the status.** The PUT is a cross-origin `fetch`. If B2's
  expired-link error response carries no `Access-Control-Allow-Origin`, the browser hides it and
  `fetch` rejects with a bare `TypeError` (no status), so a status-only check would never fire.
  Nobody has tested B2 yet, so the design assumes the status may be invisible and uses two
  triggers:
  1. **Primary, status-free: elapsed time.** Record `linksIssuedAt` (a `performance.now()` value)
     when the targets come back from `/uploads`. The server's TTL is 15 min, and the client does not
     learn it from the API, so keep a constant in `lib/limits.ts` equal to the default
     `UploadURLTTL` (or have `/uploads` return `expires_in_seconds` and read it, preferred, a
     one-field backend addition). A PUT that fails for **any** reason (a rejected `fetch`, 401,
     403) while `elapsed >= TTL - margin` (margin 60 s) counts as an expiry and is relinked.
  2. **Secondary, status: 403, and 401 if spike step 5 shows B2 uses it.** It covers a link that
     expired earlier than the client's clock says (clock skew, a long-suspended tab). Only add it
     once step 5 records that the status is readable from the browser. Until then it is harmless but
     may never fire.
- `put()` throws a `StorageError extends Error` with `status?: number` (undefined when `fetch`
  rejected), instead of a bare message.
- Keep each file's `sha256` from the hashing step (the same map the batch request is built from).
- In the per-file worker: if the PUT of the original **or** the thumbnail fails and either trigger
  holds, call `relink(file)` once.
  1. `POST /api/events/v1/:id/uploads` with one entry `{size_bytes, sha256, thumbnail_size_bytes?}`.
     It needs the thumbnail size, or the thumbnail would be skipped.
  2. If the answer is `duplicate: true`, another tab or an earlier run finished it. Mark the item
     `skipped` ("Already uploaded") and stop.
  3. Otherwise PUT the original and the thumbnail to the new targets, then `/complete` with the
     returned `photo_id` (the same id as before).
- **At most one relink per file.** A second failure fails the item with the storage message. A real
  signature or CORS problem must not loop. Relinking resets `linksIssuedAt`, and the one-relink cap
  stays.
- 5xx, and network errors **before** the TTL window, stay the user's retry (the existing "failed"
  state), not an automatic one.
- **A hash-less re-issue route is not needed.** The hash is on the client for the whole session. A
  page reload loses the `File` objects anyway, and re-selecting the files goes through the normal
  dedup path, which already re-links pending rows. Do not add `POST /uploads/:photoID/link`.

### Edge cases

- Expiry can hit every file still queued when the user walks away. Each file relinks on its own, so
  the load is one small JSON request per file, at the pool concurrency.
- The old link stays valid until its own expiry. A PUT with both links is harmless, because the same
  key is overwritten with the same bytes (the hash is verified at `/complete`).
- A relink answered `409 upload_conflict` (a race on the unique index) is retried by the same
  409-retry the batch request already has. Don't count it as the one relink.
- A relink for a photo that went `failed` in the meantime gets a **new** row, since failed hashes
  leave the index. The new `photo_id` must replace the old one for `/complete`.
- `/complete` answering `not_uploaded` after a successful PUT is not an expiry. Leave it as it is.

### Tests (`frontend/tests`, bun test, mock `fetch`)

- Status-free trigger (the primary one): a fake clock past `TTL - margin` and a PUT whose `fetch`
  rejects with a `TypeError` (no status), then 200 on the retry: one extra `/uploads` call with a
  single `sha256` entry, the second PUT uses the new URL, `/complete` uses the returned
  `photo_id`, final state `done`.
- The same rejected `fetch` **inside** the window (clock early): no relink, state `failed`.
- Status trigger: a PUT that answers 403 once, then 200: relinked as above (add the 401 case only if
  spike step 5 says B2 uses it).
- Two failures in a row after expiry: state `failed`, exactly one relink call.
- The relink answers `duplicate: true`: state `skipped`, no PUT.
- A 403 on the thumbnail PUT only: relinked, and the thumbnail size is in the relink request.
- A 500 on the PUT: no relink call.
- The relink response with a different `photo_id` (failed in the meantime): `/complete` uses the new
  id.
- Backend, one service test if missing: re-presign for a pending hash keeps the row id and the batch
  id (the shipped behaviour, covered here so a later change cannot lose the contract this relies
  on).

---

## 3. Option B: storage-verified hash

### Intent

Today the browser's SHA-256 is **trusted at request time and verified at `/complete`**: Task 4's
`CompleteUpload` streams the stored object through SHA-256 and rejects a mismatch with
`hash_mismatch`. That is correct, but every photo is downloaded once from B2 (egress), and the bad
bytes are already stored when it is caught.

Option B signs the hash into the presigned PUT as `x-amz-checksum-sha256`, so **storage refuses a
body whose SHA-256 does not match at PUT time**. If B2 enforces it, the full download at
`/complete` can be dropped for those rows, which saves one egress per photo. The stored encoding
needs no change, because `content_sha256` is already the base64 of the raw digest, which is what S3
puts in that header.

**It is gated by a spike.** Do not write the code until the spike passes against real B2.

### The spike (needs real B2 credentials and a bucket)

Run each against B2 and against LocalStack (`docker-compose.yml` already has one, which also
catches SDK-side problems cheaply). Use a throwaway key and a 1 MB file.

1. **Matching bytes → 200.** Presign with `ChecksumSHA256` set (the snippet below), PUT with
   `curl -X PUT -H "Content-Length: n" -H "x-amz-checksum-sha256: <b64>" --data-binary @file "<url>"`.
2. **Different bytes of the same length → refused.** Same URL, a file with one flipped byte. Expect
   400 `BadDigest` or similar, and **no object** left in the bucket (`Stat` answers not found). A 200
   here means B2 ignores the header, and **option B is dead**: keep the `/complete` re-hash.
3. **A browser `fetch` PUT from the frontend origin passes CORS.** From `https://localhost` and then
   the deployed origin, `fetch(url, {method: "PUT", headers, body})` with the exact headers the API
   returns. The bucket's CORS rule must allow the `x-amz-checksum-sha256` request header. Check it
   with a preflight first:
   `curl -i -X OPTIONS -H "Origin: https://localhost" -H "Access-Control-Request-Method: PUT" -H "Access-Control-Request-Headers: content-type,x-amz-checksum-sha256" "<url>"`.
   `Content-Length` is a forbidden header in browsers, so the browser sets it by itself. Confirm
   that the existing flow's header map works with a Blob body.
4. **The SDK adds no unsignable header.** The SDK's default `RequestChecksumCalculation` is
   `WhenSupported`, and `internal/storage/storage.go` does not override it. Print the presigned URL
   and check `X-Amz-SignedHeaders`.
   - It must contain `x-amz-checksum-sha256`, and be a *signed header*, not a query parameter that
     storage might ignore.
   - It must not contain anything else the browser cannot or should not send, such as
     `x-amz-sdk-checksum-algorithm` or a CRC32 trailer.
   - If it does, set `o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired` on
     the s3 client (the constant exists in the installed `aws-sdk-go-v2 v1.47.3`) and re-run the
     whole existing storage test suite, because `DeleteObjects` still needs a checksum.
5. **What a browser sees for an expired link** (feeds section 2's status trigger): presign with a
   short TTL, wait it out, then PUT with a `fetch` **from the frontend origin**, not curl. Record
   (a) the status B2 answers, 403 or 401 (curl can also show it), and (b) whether the browser can
   read it, that is, whether the error response carries `Access-Control-Allow-Origin`. If `fetch`
   throws a bare `TypeError`, the status is unobservable and section 2 stays on its elapsed-time
   trigger alone. Nobody has run this against B2 yet.

**Results on real B2, 2026-11-18** (region `eu-central-003`, `aws-sdk-go-v2/service/s3 v1.114.3`, 1 MB objects):

| Step | Result |
|---|---|
| Control, link without a checksum | 200 |
| 1. Checksum link, matching bytes | 200 |
| 2. Checksum link, one flipped byte | 400 `BadDigest`, no object stored |
| 3. Browser preflight from `https://localhost` | 403 `AccessDenied`, until the bucket has a CORS rule |
| 4. Signed headers | `content-length`, `host`, `x-amz-checksum-sha256`, nothing else |
| 5. Expired link | 401 `UnauthorizedAccess`, no `Access-Control-Allow-Origin` |

B2 enforces the checksum, so option B can be built. Steps 3 and 5 were repeated with the upload CORS
rule in place: the preflight from `https://localhost` answers 200 and allows `PUT`, `content-type` and
`x-amz-checksum-sha256`, another origin gets 403, and a real PUT returns `Access-Control-Allow-Origin`.
An expired link still answers 401 with no `Access-Control-Allow-Origin`, so a browser cannot read that
status and section 2 relies on its elapsed-time trigger alone. A rule made in the dashboard is a native
rule, which B2 refuses to change through the S3 API, so use `b2_update_bucket`. Step 2 was repeated at the 20 MiB upload
limit with only the last byte flipped: 400 `BadDigest`, nothing stored, and matching bytes answered 200.

**Known risk.** Backblaze's guide "Use the AWS SDK for Go with Backblaze B2"
(`backblaze.com/docs/cloud-storage-use-the-aws-sdk-for-go-with-backblaze-b2`) listed
`x-amz-checksum-sha256` among the headers B2 did not yet accept, and told users to pin the SDK
because newer versions send checksum headers by default. That page may be out of date, and the
repo's existing comment already notes that B2 returns no response checksums. So treat B2 support as
unknown until step 2 passes. Record the result and the date in the doc or in `README.md`.

### Code changes (only after the spike passes)

- `interfaces.Blobs.PresignUpload(ctx, bucket, key, contentLength int64, checksumSHA256 string)`.
  Empty means no checksum, so thumbnails pass `""`. Covers always sign theirs (section 1). Update
  `storage.Store`, `FakeBlobs` (record the value), and every caller.
- `storage.PresignUpload`: when non-empty, set `PutObjectInput.ChecksumSHA256 = aws.String(sum)`. The
  existing loop that copies `presigned.SignedHeader` into `Headers` then hands the browser
  `X-Amz-Checksum-Sha256` to replay, and nothing in the handler or the frontend `put()` has to
  change. Validate: the value must be 44 chars of base64 that decode to 32 bytes, else return an
  error. The service has already checked this.
- `RequestUploads` signs the checksum into the original photo's link when the row is new and the
  setting is on, **or when the existing row has `ChecksumSigned == true`, whatever the setting says**
  (the relink case below).
- **Dropping the `/complete` download.** The download in `CompleteUpload` may be skipped only for a
  row whose link was signed with the checksum. Add `checksum_signed boolean NOT NULL DEFAULT false`
  to `photos` (migration `00004`). Set it on **row creation** only, true when the presign carried
  the checksum. A relink never sets it.
  - Reason: a link signed before the rollout stays valid for 15 minutes. If a relink could flip the
    flag, the old unsigned link could still upload unverified bytes into a "verified" row.
  - `CompleteUpload`: `if photo.ContentSHA256 != "" && !photo.ChecksumSigned { rehash }`. Keep the
    `Stat`, size and prefix checks as they are.
- Roll out behind a setting (`UPLOAD_CHECKSUM_SIGNING`, default off) so it can be turned off if a
  B2 change breaks browser uploads. **The setting gates new rows only.** When off, new rows are
  created with the flag false and `/complete` re-hashes them, exactly as today. A relink of an
  existing row signs the checksum **iff `photo.ChecksumSigned` is true**, regardless of the setting.
  If the setting gated relinks, turning it off would re-issue an unsigned link for a row still
  marked `checksum_signed = true`, and `/complete` would skip the re-hash and accept unverified
  bytes, exactly when the escape hatch is used. The cost is that a flag-true row's relink may still
  hit a B2 problem with the header after the setting is off. If that happens, reset the pending rows
  with a one-off `UPDATE photos SET checksum_signed = false WHERE status = 'pending'`, which is safe
  because unflagged rows are re-hashed at `/complete`. Do it only after the setting is off, so no
  new link is issued in between.

### Edge cases

- **Failure mode if CORS misses the header:** every browser PUT fails at the preflight, with no
  useful message, so spike step 3 is the one that matters. The setting above is the escape hatch
  for new photo rows only. Covers always sign the header, so a cover upload that fails at the
  preflight needs the bucket's CORS rule corrected.
- Thumbnails have no stored hash and are not covered. They keep the prefix sniff.
- A client that lies about the hash now fails at the PUT (storage 400), not at `/complete`. The
  frontend shows "storage rejected the upload (400)". Make that message clearer for 400.
- If B2 accepts the header but only validates it on small objects or ignores it on large ones
  (possible: step 2 tests one size), repeat step 2 at `MaxUploadBytes`.
- The checksum has to be of the whole body, so it is only valid because uploads are single PUTs
  (no multipart). Revisit if multipart is ever added.

### Tests

- `internal/storage/storage_test.go` (no network): presign with a checksum, parse the URL, and
  assert `x-amz-checksum-sha256` is in `X-Amz-SignedHeaders`, is returned in `Headers`, and no other
  checksum or SDK-algorithm header is signed. Without a checksum, none is present. A malformed
  checksum is an error.
- Service unit tests: `FakeBlobs` records the checksum for the original and `""` for the
  thumbnail, on a new row and on a relink. With the setting on, a new row has `ChecksumSigned`. A
  relink of a flag-false row stays unsigned and flag-false under both settings (the flag is set at
  creation only).
- **Setting off, flag-true row, relink: the relinked link is still signed** (the fake records the
  checksum) and the row stays flag-true. A flag-false row is relinked unsigned even with the setting on.
- `CompleteUpload`: a flag-true row does not read the object body (assert the fake's read counter is
  zero) and a flag-false row still re-hashes and still rejects `hash_mismatch`.
- Smoke (`tests/smoke`, skip when the endpoint is absent): spike steps 1 and 2 as an automated test
  against LocalStack, and against B2 when credentials are in the environment. Step 3 stays manual
  (browser), recorded in the spike notes.
- Integration: migration `00004` and the AutoMigrate no-DDL guard.

---

## Decided, and still open

- **Decided:** a cover is a **separate upload** through the two routes above, not a pick of an
  existing photo. No `CopyObject` in `Blobs` is needed.
- **Open (spike step 5):** what B2 answers for an expired presigned PUT (403 or 401), and whether a
  browser can read it. Section 2 works without the answer, because its primary trigger is elapsed
  time.
