# Frontend → backend change requests

The web app (`frontend/`, Bun + React, `bun src/index.ts` on :3000, user bundle at `/`, admin bundle
at `/admin`) is being built ahead of the backend. These are the backend and infra changes it needs,
most important first. Paths are relative to `services/event-service/` unless they say otherwise.

## 1. Event cover photo (most important)

**Done, with a different contract from the original request below.** `POST /v1/:eventID/cover` takes
`{"size_bytes": n, "sha256": "<base64>"}` and answers `{"upload_id": "<uuid>", "upload": {...}}`.
`POST /v1/:eventID/cover/complete` takes `{"upload_id": "<uuid>"}`. A bad size, hash or upload id answers
`400 invalid_cover`. Each upload has its own key, `events/<event_id>/covers/<upload_id>.jpg`, and
`GET /v1/` and `GET /v1/:eventID` return `cover_url`. The schema comes from goose migrations `00003` and
`00005`, not `AutoMigrate`. The design is section 1 of
`docs/superpowers/specs/2026-11-18-event-covers-and-upload-relinks-design.md`. The text below is the
original request and is kept for history.

**Why.** The Events grid and the admin event page show one cover image per event. Nothing stores one
today, and picking "the first photo" would leak photos a user does not appear in.

```text
Event columns   cover_bucket, cover_key   json:"-"        (AutoMigrate)
Event field     cover_url                 json:"cover_url,omitempty", gorm:"-"
                set by GET /v1/ and GET /v1/:eventID, signed with PresignDownload
                and settings.UploadURLTTL (same as photo URLs), left out when cover_key is ""

POST /v1/:eventID/cover            RequireAdmin
  body  {"size_bytes": n}          1 <= n <= MaxUploadBytes, otherwise 400
  200   {"upload": {"url", "method", "headers"}}    interfaces.PresignedUpload, a PUT
  404   event_not_found

POST /v1/:eventID/cover/complete   RequireAdmin
  200   the Event, with cover_url
  404   event_not_found
  422   {"error": "upload_rejected", "message": "<reason>"}    the same UploadRejection shape
```

**Where it goes.**
- `internal/models/event.go`: the two columns plus `CoverURL`. There are no migration files.
  `AutoMigrate` in `internal/database/postgres.go` is the schema history, so follow the
  `create-migration` skill. Use `gorm:"-"` on `CoverURL` so it never becomes a column (see the
  `PhotoCount` comment for why `->` would be wrong here).
- `internal/objectkey/objectkey.go`: add `Cover(eventID) = events/<id>/cover.jpg`. The key is
  derived and never comes from the client, for the same reason `Original` is.
- `internal/service/events.go`:
  - `RequestCover`: `requireEvent`, the size check, then `PresignUpload(settings.Bucket, objectkey.Cover(id), n)`.
  - `CompleteCover`: the same gate as `CompleteUpload`.
    1. `Stat`. If the object is missing, return `reasonNotUploaded` and delete nothing.
    2. If the size is over `MaxUploadBytes`, return `reasonTooLarge`.
    3. Run `ReadPrefix(signatureBytes)` and then `acceptedImage`. If it fails, return
       `reasonUnsupportedFormat`.

    Then set the columns. Don't reuse `rejectUpload`, because it calls
    `photos.MarkFailed`. Write a small cover version that deletes the object and returns
    `&UploadRejection{}`.
  - `List`/`Get`: sign `cover_url` for each event that has a `cover_key`. As in `photoViews`, a
    signing error fails the request.
- `internal/handlers/events.go` and `internal/app/app.go` (the route table at lines 431-442):
  two handlers and two routes, both behind `middleware.RequireAdmin()`. Errors go through the
  existing `mapServiceError`.

**Edge cases.**
- **Re-upload** overwrites the same key. Because the old cover object is gone after an overwrite,
  a rejected re-upload must also clear `cover_bucket`/`cover_key`. Otherwise `cover_url` points
  at a deleted object.
- **DeleteEvent** must delete `objectkey.Cover(id)` as well. Add it next to the
  `ListObjectKeys` result, using `settings.Bucket`, plus `cover_bucket` if it is set and
  different. Use the derived key so that a cover that was PUT but never confirmed is still
  cleaned up. Today `ListObjectKeys` (`internal/repository/event_repository.go`) only lists
  photo rows, so a cover would be orphaned.
- **Visibility** needs no new check. `cover_url` only appears on List/Get, which are already
  limited by `caller.visibleTo()`.
- **Extension:** `.jpg` is only a label. The format that counts is the sniffed one, as with
  photos (`objectkey.DefaultExtension`).
- **Frontend fallback:** until this ships, the frontend treats 404/405 from these routes as
  "not available yet". Fiber's unmatched-route 404 has the body `{"error":"404"}`. Once the
  routes exist, `event_not_found` means a real missing event.

## 2. Serve the frontend through Caddy, on the same origin

**Done.** `caddy/Caddyfile` proxies the catch-all to `frontend:3000` and takes its site address
from `SITE_ADDRESS` (`localhost` in dev, `<server-ip>.sslip.io` with no domain);
`caddy/routes_test.sh` checks the routes. The text below is the original request.

**Why.** The OAuth exchange (`/api/auth/v1/oauth/exchange`), the refresh call and every `/api/*`
call in `frontend/src/api.ts` use relative URLs and rely on cookies, so the app and the API must
share one origin.

```caddy
# caddy/Caddyfile: replace the final catch-all `handle { respond 404 }` with these two
handle /api/* {
	header Content-Type application/json
	respond `{"error":"not found"}` 404
}
handle {
	reverse_proxy frontend:3000
}
```

- `frontend/Dockerfile`: start from an `oven/bun` image, run `bun install --frozen-lockfile`
  (a `bun.lock` exists), then `CMD ["bun", "run", "start"]` (the start script is
  `NODE_ENV=production bun src/index.ts`) and expose 3000.
- `frontend/docker-compose.yml`: one service named `frontend`, built from `.`, on the `smartdrive`
  network that Caddy uses.
- Root `Makefile`: change `COMPOSE_FILES` to
  `docker-compose.yml $(wildcard services/*/docker-compose.yml) $(wildcard frontend/docker-compose.yml)`.
- The site-level `request_body` 10MB ceiling does not affect uploads. Photo and cover bytes go
  straight to storage on the presigned PUT, and only small JSON passes through Caddy.
- CORS (`FRONTEND_URL`, which defaults to `http://localhost:5173`) is irrelevant behind Caddy. It
  only matters if someone runs the app directly on :3000 against the API.

## 3. Server-side name search

**Done.** `GET /v1/` takes `q` (trimmed, at most 200 bytes, else 400), matched with `ILIKE` and
`ESCAPE '\'` so `%`, `_` and `\` are literal. `total` counts the filtered set and visibility still
applies. The Events page searches through it, debounced by 300 ms. The text below is the original
request.

The Events page filters names on the client, but `listEvents` fetches `?limit=100`, so search only
sees the newest 100 events.

```text
GET /v1/?q=<text>&limit&offset    case-insensitive substring match on name (ILIKE, with % and _ escaped)
                                  total counts the filtered set; visibility rules unchanged
```

This lands in `EventRepository.List`/`Count` plus the handler's query parsing. An empty `q` means
no filter.

## 4. Confirmations, no change needed

- `photo_count` already comes back on every event, and `cover_url` (request 1) is the only extra
  event-level field the frontend needs.
- The user Events page shows only the events the caller appears in. That is already how `GET /v1/`
  behaves for non-admins (README: "a user only the ones they appear in"), so nothing changes.
  Please confirm this is the intended long-term rule.
