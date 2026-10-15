# Pre-deploy checklist

Everything here is outside the service code — the work that has to happen before or at
deployment. **This project has never been deployed**, so none of it is a migration: there is no
existing token population, no client polling anything, and nothing to stay compatible with.

Ordered by what blocks what.

---

## 1. Fix the root compose network — blocks all edge traffic

`docker-compose.yml` at the repo root declares the `caddy` service without a `networks:` key, so it
joins the default network (`smartdrive_default`) while the services sit on `smartdrive_smartdrive`.
Every proxied request 502s with `no such host`.

Verified by reading the file: `kafdrop` and `pgadmin` both declare `networks: [smartdrive]`; the
`caddy` block (lines 2-11) does not.

```yaml
  caddy:
    image: caddy:2.11.4-alpine
    restart: unless-stopped
    networks: [smartdrive]      # ← add this line
```

**Consequence of leaving it:** end-to-end verification through the edge is impossible. This branch's
edge check is reported as **blocked, not passed** — the service-level surface is verified, the path
through Caddy is not.

## 2. Register the Google OAuth redirect URI

The callback moved to `/v1/oauth/google/callback`, which through the edge is
`/api/auth/v1/oauth/google/callback`.

- Add that URI to the Google console's authorized redirect URIs.
- Set `GOOGLE_REDIRECT_URL` to match. `.env.example` currently shows the local form,
  `http://localhost:8081/v1/oauth/google/callback`.

Without both, OAuth fails at the provider. Nothing in the repo can detect this.

## 3. Set `TRUSTED_PROXIES` at deploy

`.env.example` ships it empty. Empty means **trust nothing**, which degrades silently to a single
shared rate-limit bucket: every client behind Caddy gets 10 requests/minute *in total*.

Set it to **Caddy's own address**, not a range:

- **Not** `Private: true`, and **not** the compose subnet. Port 8081 is published, so a caller on the
  host reaches the container from the bridge gateway — which is itself inside RFC1918 and inside the
  subnet. Either would trust a forged `X-Forwarded-For` and hand back the bypass the setting exists
  to close.
- Pinning the proxy's `ipv4_address` in compose was attempted and is **unsafe as the files stand**: a
  network block without `ipam` recreates the network with containers still attached, and adding
  `ipam` afterwards fails with "has active endpoints". See `ROADMAP.md`'s deviations section.

**Nothing reports this failure.** The route is up, `/ready` returns 200, `validate()` passes, and no
log line is written.

## 4. Seed the first admin

No endpoint can set a role, by design — the first admin is an ops step:

```sql
UPDATE users SET role = 'admin' WHERE email = '<the account>';
```

The `role` column is `varchar(16) NOT NULL DEFAULT 'user'` with a `CHECK` constraint allowing only
`'user'` and `'admin'`, so a typo fails loudly rather than silently.

The change takes effect **within one access-token lifetime (15 minutes)** — `role` is a token claim,
not a per-request lookup. A signed-in admin keeps their old claim until the token rotates.

## 5. Point event-service's `JWKS_URL` at the discovery path

The `/jwks` convenience alias has been **deleted**; only the standard discovery path remains.

```
JWKS_URL=http://auth-service:8081/.well-known/jwks.json
```

If it still points at `/jwks`, event-service gets a 404, caches nothing, and answers **503 on every
request**. (It was already broken that way before this branch — `/jwks` never existed on `main`.)
The session working on event-service has been notified.

**Merge coordination — read this before merging `pr-23-events`.** That branch independently added the
same `/jwks` route to *its* copy of auth-service (`cmd/api/main.go` registers both paths), and six
references to the old URL live on it as required config. **Decide which side wins when the two
land.** Merging `pr-23-events` without resolving it will resurrect the route this branch just
deleted, and event-service will be configured for a path that no longer exists.

---

## Known, not blocking

- **`make test` and `make test-go` without `SERVICE=`** walk services and root directories that do
  not exist. Use `make test-go SERVICE=auth-service`.
- **The `role` claim is enforced nowhere in auth-service.** It has no admin route by design. All
  enforcement lives in event-service, so the RBAC feature is inert until that side lands.
- **Issue #54 stays open** (refresh-token lifecycle): rotation is find-then-revoke, so two concurrent
  refreshes can each mint a pair, and `RevokeAllForUser` has no caller. Both are documented
  deviations rather than fixed.
- **`/health` is still an alias of `/ready`.** Its original justification was clients polling that
  path; with nothing deployed, `/ready` alone would do. Kept because it was an explicit choice — one
  line to remove if you want it gone.

## Deliberately not done

Reported rather than fixed, in rough order of value:

- **face-recognition's keyless-token fallback** (~45 lines): now dead, since every token carries a
  `kid`. Removing it means changing a verifier's behaviour, which deserves its own review.
- **The unit package's three test-local error-envelope copies**: two render a shape production does
  not. Verified inert — a reviewer instrumented all three and ran the package, finding two benign
  firings. The real fix is deleting them for the real app constructor.
- **The remaining audit findings**: a repo-wide audit produced 24; 2 were applied as real defects and
  the other 22 were individually ruled on, most as test-helper duplication with no defect behind it.
