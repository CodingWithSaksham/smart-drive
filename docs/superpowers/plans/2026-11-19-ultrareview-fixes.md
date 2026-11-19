# Ultrareview Fixes Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Fix the 16 still-open findings from the two ultrareviews of the 65 unpushed commits on `main`.

**Architecture:** Most fixes are local edits: event-service (Go, Fiber v3 + GORM + goose) and frontend (React 19 on Bun, no router library). Three of them add something new: a `GET /v1/limits` route that the admin page reads once per run, a reconciler sweep for abandoned pending photos, and one image converter shared by the whole browser tab.

**Tech Stack:** Go 1.26, Fiber v3, GORM, goose SQL migrations, React 19, Bun test, `@imagemagick/magick-wasm` 0.0.46.

**Spec:** this plan's Context and Findings sections (no separate spec doc; the findings came from two ultrareview runs, `feat/frontend → origin/main` and `main → feat/frontend`).

## Context

The two ultrareviews covered `origin/main..main`, split at `58fb113`. 19 findings came back. I checked each one against `main`:
- **Already fixed on `main`:** "one unreadable file fails the chunk" (`prepare` now fails per file), and the over-limit half of "one bad size fails the batch".
- **Ignored:** the ponytail hooks' "missing" files exist locally, untracked.
- **Left to the user:** the stale Caddyfile header comment, because `caddy/Caddyfile` carries the user's uncommitted edits.

The user chose:
- a limits endpoint, rather than hard-coded limits;
- a sweep of stale pending photos;
- shrinking covers in the browser before upload;
- a "Load more" button for paging.

## Findings → tasks

| Finding | Task |
|---|---|
| Duplicate SHA-256 spelling check (storage + service) | 1 |
| `.env.example`: CORS checksum header "only when signing is on", but covers always sign | 1 |
| Stale `/etc/hosts` + `api.smartdrive.app` comment in event-service compose | 1 |
| No index on `events.cover_key` (sweep scans `events` per row) | 2 |
| `photo_count` counts pending and failed rows | 2 |
| Rejected upload's bytes left forever when `FailPending` errors | 3 |
| Hard-coded `MAX_UPLOAD_BYTES` / `MAX_UPLOAD_BATCH` in the frontend | 4 |
| Empty file fails the whole `/uploads` batch | 4 |
| One converter per run, so overlapping runs decode at the same time | 5 |
| `MAX_PIXELS` checked only after a full decode | 5 |
| Covers served full size | 6 |
| No paging past 100 events / 200 photos | 7 |
| Expired `cover_url` / photo URL with `loading="lazy"` shows a broken image | 7 |
| `/auth/callback?code=` stays in history, so Back re-spends the code | 8 |
| A `/faces/me` 401 clears the session during sign-in | 8 |
| `make up` doesn't start the frontend container | 9 |

## Global Constraints

- Work in a new worktree on a new branch from `main`: `git worktree add .claude/worktrees/ultrareview-fixes -b fix/ultrareview-findings main`. The main checkout is on `feat/frontend` with the user's uncommitted edits, so don't touch it.
- event-service tests use stdlib `testing` only, in the folder of the code under test, with fakes in `internal/testutil`. Never add testify or testcontainers.
- With a database up, run Go tests with `-p 1`: `DATABASE_URL=postgres://… go test ./... -p 1 -race -count=1`.
- Schema changes use the `create-migration` skill. The next file is `migrations/00007_<snake_name>.sql`. `TestTheModelsMatchTheMigrations` must pass, so GORM tags change together with the SQL.
- Frontend: `cd frontend && bun test && bun run typecheck && bun run build`, all exit 0.
- Commits use conventional style (`type(scope): summary`), one per task. No Claude or AI attribution anywhere. Never push or merge.
- Run CodeRabbit (`coderabbit:code-review`) after the code tasks, before reporting.

## Review Focus

1. A pending photo is relinked just before the 24 h cutoff while the sweep runs. The relink must win, and its object must not be deleted. Pinned in Task 3.
2. `GET /v1/limits` fails (network error, or a 404 from an older event-service). Uploads must proceed with the built-in limits. Pinned in Task 4.
3. One run's converter closes while another run's file is converting. The other run's file must still convert. Pinned in Task 5.
4. An image that is broken for good, not just expired. The page must refetch at most once per page per 60 s, with no loop. Pinned in Task 7.
5. A cover already at or under 1600 px, or one the browser can't decode. It must upload unchanged. Pinned in Task 6.

---

### Task 1: event-service: one SHA-256 check, and corrected deploy notes

**Files:**
- Modify: `services/event-service/internal/utils/` (new `sha256.go`)
- Modify: `internal/service/events.go:825-828` (delete `validSHA256`; call the shared helper)
- Modify: `internal/storage/storage.go:184-190`
- Modify: `services/event-service/.env.example:35`
- Modify: `services/event-service/docker-compose.yml:131-137`
- Test: `internal/utils/sha256_test.go`

**Interfaces:**
- Produces: `utils.ValidSHA256(value string) bool`, which is true only for the standard padded base64 of a 32-byte digest, round-tripped.

- [ ] Write `TestValidSHA256` (table): the base64 of `sha256.Sum256([]byte("x"))` is true. False for: `""`, the URL-safe alphabet, an unpadded value, a valid digest with an embedded `\n`, and the base64 of 31 bytes.
- [ ] Run `go test ./internal/utils -run TestValidSHA256`. Expect FAIL (undefined).
- [ ] Move the body of `validSHA256` into `utils.ValidSHA256`. Call it from `service` and from `storage.PresignUpload`, keeping the existing error text.
- [ ] Change `.env.example:35`: the bucket's CORS rule must allow `x-amz-checksum-sha256` whatever this flag says, because cover uploads always sign it. The flag only decides whether photo uploads sign it.
- [ ] Replace the compose comment at lines 131-137: the browser reaches LocalStack through `B2_PUBLIC_ENDPOINT_URL=http://localhost:4566`, so no `/etc/hosts` entry is needed.
- [ ] Run `go vet ./... && go test ./... -race -count=1`. Expect all ok.
- [ ] Commit: `refactor(event-service): keep one SHA-256 spelling check and correct the CORS note`

### Task 2: event-service: cover-key index and an honest photo_count

**Files:**
- Create: `migrations/00007_cover_key_index_and_pending_sweep.sql`
- Modify: `internal/models/event.go:46` (the `CoverKey` tag), `internal/models/photo.go:142` (the `UpdatedAt` tag)
- Modify: `internal/repository/event_repository.go:29` (`photoCountSelect`)
- Test: `tests/integration/repository_test.go`

**Interfaces:**
- Produces: the index `idx_events_cover_key` on `events(cover_key) WHERE cover_key <> ''`, and the index `idx_photos_pending_sweep` on `photos(updated_at) WHERE status = 'pending'`, which Task 3's sweep relies on.

- [ ] Write `TestPhotoCountExcludesPendingAndFailed` (integration): an event has photos with statuses pending, failed, uploaded, queued and completed. `List` and `Get` report `photo_count == 3`.
- [ ] Run it with `DATABASE_URL` and `-p 1`. Expect FAIL (5 != 3).
- [ ] Use the `create-migration` skill to write migration 00007 with both partial indexes, and the matching GORM `index:…,where:…` tags. `UpdatedAt` keeps its existing `idx_photos_reconcile_sweep` tag and gains the second.
- [ ] Change the subquery to count `status IN ('uploaded','queued','completed')`, and update the comment above it.
- [ ] Run `go test ./... -p 1 -race -count=1` with `DATABASE_URL`. Expect all ok, including `TestTheModelsMatchTheMigrations` and the migrate tests.
- [ ] Commit: `fix(event-service): count only uploaded photos and index cover keys`

### Task 3: event-service: sweep abandoned pending photos

**Files:**
- Modify: `internal/interfaces/interface.go:126-164` (`PhotoRepository`)
- Modify: `internal/repository/photo_repository.go`
- Modify: `internal/service/events.go`: in `RequestUploads`, the pending-row branch near lines 744-747. Also fix the `rejectUpload` comment at lines 1137-1143.
- Modify: `internal/service/reconcile.go`: new constants, a third guarded pass in `StartReconciler`, and the new sweep
- Modify: `internal/testutil/fakes.go` (fake `PhotoRepository`)
- Modify: `services/event-service/README.md` (reconciler section)
- Test: `internal/service/reconcile_test.go` (or the existing reconcile test file), `tests/integration/repository_test.go`

**Interfaces:**
- Consumes: `idx_photos_pending_sweep` (Task 2).
- Produces:
  - `TouchPending(ctx, id uuid.UUID) error` sets `updated_at = now()` while the photo is still pending.
  - `FailStalePending(ctx, id uuid.UUID, cutoff time.Time, code string) (bool, error)` runs `UPDATE … SET status='failed', failure_code=? WHERE id=? AND status='pending' AND updated_at < ?` and reports whether it changed a row.
  - `(*EventService).SweepAbandonedUploads(ctx) (int, error)`.
  - Constants: `pendingAbandonAfter = 24 * time.Hour` and `FailureUploadAbandoned = "upload_abandoned"`. Put the code next to the existing failure codes.

- [ ] Write the service tests, using the fakes:
  - `TestSweepAbandonedUploadsDeletesOriginalAndThumbnail`: a pending photo 25 h old is marked failed `upload_abandoned`, and both keys are deleted.
  - `TestSweepAbandonedUploadsSkipsRecentPending`: a pending photo 23 h old is untouched.
  - `TestSweepLosesToRelink`: an old pending photo is touched by `RequestUploads` before the claim. The claim answers false and nothing is deleted.
  - `TestRelinkTouchesPendingRow`: `RequestUploads` with the hash of a pending photo calls `TouchPending` for it.
- [ ] Write `TestFailStalePendingIsGuarded` (integration). The claim refuses a row that is not pending, and a row whose `updated_at` is at or after the cutoff.
- [ ] Run both. Expect FAIL.
- [ ] Implement the two repository methods and the fakes. `RequestUploads` calls `TouchPending` on the pending-row branch before presigning. The sweep uses `ListStale([pending], now-pendingAbandonAfter, reconcileBatch)`. For each row it claims with `FailStalePending` against the same cutoff, and only a won claim deletes `photo.ObjectKey` and `objectkey.Thumbnail(...)`. Failed deletes are logged, the way `rejectUpload` does it. Run it in `StartReconciler` as a third pass with its own `utils.Guard`, after the cover sweep.
- [ ] Change the `rejectUpload` comment so it says the abandoned-upload sweep removes the bytes after 24 h.
- [ ] Run the full suite with `DATABASE_URL` and `-p 1`. Expect all ok.
- [ ] Commit: `fix(event-service): sweep pending uploads abandoned for a day`

### Task 4: upload limits come from the server

**Files:**
- Modify: `internal/service/events.go` (new method), `internal/handlers/events.go` (new handler), `internal/app/app.go:438-451` (route)
- Modify: `frontend/src/lib/api.ts`, `frontend/src/lib/limits.ts`, `frontend/src/admin/upload.ts` (`prepare`, `uploadPhotos`/`uploadAll`, `uploadCover`)
- Test: `internal/handlers/events_handler_test.go`, `frontend/tests/admin/upload.test.ts`

**Interfaces:**
- Produces:
  - Go: `(*EventService).Limits() UploadLimits`, with `type UploadLimits struct { MaxUploadBytes int64 `json:"max_upload_bytes"`; MaxUploadBatch int `json:"max_upload_batch"` }` read from `settings.MaxUploadBytes` and `settings.MaxBatchSize`.
  - The route `api.Get("/limits", middleware.RequireAdmin(), deps.Events.Limits)`, registered **before** `api.Get("/:eventID", …)`.
  - TS: `getLimits(): Promise<{ max_upload_bytes: number; max_upload_batch: number }>` in `api.ts`.
  - TS: `loadLimits(): Promise<{ bytes: number; batch: number }>` in `upload.ts`, which falls back to `MAX_UPLOAD_BYTES` / `MAX_UPLOAD_BATCH` on any error. Those constants stay and are now commented as fallbacks.

- [ ] Write the Go test `TestLimitsReportsTheConfiguredValues`: settings of 25 MiB and a batch of 40 answer `200 {"max_upload_bytes":26214400,"max_upload_batch":40}`. A non-admin gets 403. `GET /v1/limits` is not taken as an event id.
- [ ] Write the TS tests:
  - `uses the server's batch size`: limits `{batch: 2}` with 5 files makes 3 POSTs to `/uploads`.
  - `uses the server's byte limit`: limits of 25 MiB let a 21 MiB file through.
  - `falls back when /limits fails`: a 500 from `/limits` still uploads, with chunks of 100.
  - `an empty file fails alone`: one 0-byte file among 3 fails with `Empty file.`, and the POST lists 2 photos.
- [ ] Run both. Expect FAIL.
- [ ] Implement:
  - `prepare(file, converter, limits, onConvert?)` checks `file.size === 0` first (`Empty file.`), then `> limits.bytes`, using the existing message format.
  - `uploadPhotos` and `uploadCover` call `loadLimits()` once per call.
  - Chunking uses `limits.batch`, keeping `CONVERTING_BATCH` as the cap when files need conversion: `Math.min(CONVERTING_BATCH, limits.batch)`.
  - Existing upload tests whose `mockFetch` doesn't answer `/limits` must still pass through the fallback. Add a `/limits` handler only where a test needs a specific value.
- [ ] Run `go test ./... -race -count=1` and `cd frontend && bun test && bun run typecheck`. Expect all ok.
- [ ] Commit: `feat: read upload limits from event-service in the admin page`

### Task 5: one converter per tab, and the size checked before decoding

**Files:**
- Modify: `frontend/src/admin/convert.ts`, `frontend/src/admin/convert.worker.ts`
- Test: `frontend/tests/admin/convert.test.ts`

**Interfaces:**
- Consumes/produces: `createConverter(): Converter` and `Converter = { convert(file): Promise<File>; close(): void }` stay as they are, so callers don't change.

- [ ] Write the tests, using the existing fake `Worker`:
  - `two converters share one worker and one queue`: converters A and B each convert a file at the same time. Only one `Worker` is constructed, and B's `postMessage` happens only after A's reply.
  - `closing one converter leaves another's file running`: A's file is in flight and B's is queued. `B.close()` rejects only B's file, A's resolves, and the worker is not terminated.
  - `closing the owner of the in-flight file terminates the worker`: the next convert from another converter builds a fresh worker.
  - `a timeout fails only the running file`: the queued file of another converter still converts on a fresh worker.
- [ ] Run `bun test tests/admin/convert.test.ts`. Expect FAIL.
- [ ] Implement:
  - The worker, the `tail` queue and the in-flight owner move to module scope, and a converter only tracks its own queued and in-flight items.
  - `close()` rejects this converter's items still in the queue, and terminates the worker only when this converter owns the item in flight.
  - Update the "One per upload run" comment.
- [ ] In the worker, check the size before `ImageMagick.read`. `MagickImageInfo.create(bytes, settings)` pings the header (verified present in 0.0.46). If `width * height > MAX_PIXELS`, throw `Refused` with the existing message. If the ping itself throws, fall through to `read`, which reports the real error. Move the existing comment ("Checked before encoding…") to the ping.
- [ ] Browser-check the ping in Task 9: a `20000x15000` TIFF is refused quickly with the 50-million message, and the tab's memory doesn't spike.
- [ ] Run `bun test && bun run typecheck && bun run build`. Expect all ok, with no `magick` string in `dist`.
- [ ] Commit: `fix(frontend): share one image converter per tab and refuse huge images before decoding`

### Task 6: shrink covers before upload

**Files:**
- Modify: `frontend/src/admin/upload.ts`: extract the scaling from `thumbnail()`, and call it in `uploadCover`
- Test: `frontend/tests/admin/upload.test.ts`

**Interfaces:**
- Produces:
  - `downscale(file: Blob, maxSide: number, type: string, quality: number): Promise<Blob | null>`. It returns null when the image is already within `maxSide` or can't be decoded.
  - `thumbnail(file)` becomes `downscale(file, 480, "image/webp", 0.8)`, keeping its behaviour.
  - `export const COVER_MAX_SIDE = 1600`.

- [ ] Write the tests, using the stubs the thumbnail tests already use for `createImageBitmap` / `OffscreenCanvas`:
  - `a large cover is shrunk to JPEG before hashing`: a 4000x3000 cover's PUT body is `image/jpeg`, and the `/cover` request's `size_bytes` and `sha256` describe the shrunk blob.
  - `a small cover uploads unchanged`: 1200x800.
  - `an undecodable cover uploads unchanged`.
- [ ] Run it. Expect FAIL.
- [ ] Implement it. `uploadCover` runs `prepare`, then `downscale(file, COVER_MAX_SIDE, "image/jpeg", 0.85)`, and uses the result as a `File` named `<name>.jpg` when it isn't null.
- [ ] Run `bun test && bun run typecheck`. Expect ok.
- [ ] Commit: `fix(frontend): shrink event covers before upload`

### Task 7: Load more, and recovery from expired image links

**Files:**
- Modify: `frontend/src/lib/api.ts:99-103`, `frontend/src/pages/Events.tsx`, `frontend/src/pages/EventPhotos.tsx`, `frontend/src/admin/Admin.tsx:29-43, 215`
- Test: `frontend/tests/pages/Events.test.tsx`, `frontend/tests/pages/EventPhotos.test.tsx`, `frontend/tests/admin/Admin.test.tsx`, `frontend/tests/lib/api.test.ts`

**Interfaces:**
- Produces:
  - `listEvents(q = "", offset = 0)` requests `?limit=100&offset=…`, with `EVENTS_PAGE = 100`.
  - `listMyPhotos(id, offset = 0)` requests `?mine=true&limit=200&offset=…`, with `PHOTOS_PAGE = 200`. Export both page constants.

- [ ] Write the tests:
  - Events and Admin: with `total` 150 and a first page of 100, a "Load more" button appears. Clicking it requests `offset=100` and appends, and the button disappears once 150 are loaded. A new search query resets to offset 0.
  - EventPhotos: the same, counting raw rows loaded against `total`, not the filtered `completed` ones.
  - Events: firing `error` on the image at index 120 refetches `offset=100` and replaces that slice. A second `error` on the same page within 60 s doesn't refetch. EventPhotos does the same for its thumbnails.
- [ ] Run them. Expect FAIL.
- [ ] Implement it. Each page keeps the loaded items, `total` and the next offset. "Load more" is a `<button>` under the grid. `onError` on `<img>` refetches the page that holds that item, at most once per page per 60 s, tracked in a ref keyed by page offset. Admin gets "Load more" only; its covers aren't lazy.
- [ ] Remove the stale `cover_url: not sent by event-service yet` comment in `api.ts`, and the `Listed` type alias in `Admin.tsx` if `EventItem` already has `cover_url`.
- [ ] Run `bun test && bun run typecheck`. Expect ok.
- [ ] Commit: `fix(frontend): page past the first events and photos and recover expired image links`

### Task 8: sign-in callback hardening

**Files:**
- Modify: `frontend/src/lib/nav.tsx:4-10`, `frontend/src/lib/api.ts` (`api`, `getMyFace`), `frontend/src/pages/AuthCallback.tsx:34`
- Test: `frontend/tests/lib/nav.test.tsx`, `frontend/tests/lib/api.test.ts`, `frontend/tests/pages/AuthCallback.test.tsx`

**Interfaces:**
- Produces:
  - `navigate(to: string, opts?: { replace?: boolean })`, which uses `history.replaceState` when `replace` is set.
  - `api<T>(path, init = {}, retry = true, clearOn401 = true)`.
  - `getMyFace` passes `clearOn401 = false`.

- [ ] Write the tests:
  - `navigate with replace does not add a history entry`: `history.length` is unchanged, and `location.pathname` is updated.
  - `AuthCallback replaces the callback entry`: `replaceState` is called with `/events` (and with `/face` for `not_registered`).
  - `getMyFace keeps the session on a 401`: a 401 is followed by a refresh that fails, and `getSession()` is still set.
- [ ] Run them. Expect FAIL.
- [ ] Implement it. `AuthCallback` calls `navigate(…, { replace: true })`.
- [ ] Run `bun test && bun run typecheck`. Expect ok.
- [ ] Commit: `fix(frontend): keep sign-in alive when the face check fails and drop the spent code from history`

### Task 9: `make up` starts the frontend, and an end-to-end check

**Files:**
- Modify: `Makefile:21` (`COMPOSE_FILES` gains `frontend/docker-compose.yml`)

- [ ] Check that `frontend/docker-compose.yml` joins the shared `smartdrive` network under the service name `frontend`, and fix it if not.
- [ ] Run `make up`, then `curl -sk -o /dev/null -w '%{http_code}' https://localhost/`. Expect `200`. `https://localhost/api/auth/v1/oauth/google` should answer `307`/`302` to Google.
- [ ] Browser run in Chromium against LocalStack, reusing the earlier scripted setup:
  - an admin uploads through the server-provided limits;
  - two overlapping runs with HEIC files, where only one decode runs at a time;
  - a 20000x15000 TIFF is refused quickly;
  - a 4000x3000 cover is stored under 1600 px;
  - Load more on `/events` with 101 or more events;
  - Back after sign-in doesn't show "Sign-in link expired".
- [ ] Run the event-service suite (with `DATABASE_URL`, `-p 1`) and the frontend suite once more on the branch tip.
- [ ] Run CodeRabbit on the branch, and fix the valid findings.
- [ ] Commit: `fix(make): start the frontend with the dev stack`
- [ ] Report to the user with the commits, the test results, and what wasn't checked. Merging to `main` and pushing are left to the user.

## Verification (end to end)

- `cd services/event-service && go vet ./... && DATABASE_URL=… go test ./... -p 1 -race -count=1`: all ok.
- `cd frontend && bun test && bun run typecheck && bun run build`: exit 0.
- Task 9's browser scenarios pass through Caddy at https://localhost.
- CodeRabbit has no unaddressed major findings.
