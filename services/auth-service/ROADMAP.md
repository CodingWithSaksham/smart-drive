# auth-service roadmap

auth-service is the identity service of the platform: it registers accounts, verifies email, signs the
access and refresh tokens every other service trusts, and publishes the public half of its signing key
as a JWKS. Clients reach it through Caddy at `/api/auth/*`.

This document records the decisions the code cannot state by itself — what was chosen, what was
rejected, and what the choice costs. It is deliberately the same shape as the sibling event-service
roadmap: someone who has read one should be able to read the other. That sibling lives on the unmerged
`pr-23-events` branch — `services/event-service/` in this tree holds nothing but a compose file — so
where a claim below is about event-service's own code or README, it was read there and is not checkable
from this branch.

**The roles section below is a specification, not a description.** It was written before any RBAC code
existed, which is a requirement of #60: the semantics are settled here first, and the implementation
follows. Where the code and this section disagree, the code is wrong.

## Roles and permissions

**There are exactly two roles, `user` and `admin`.** They are the two values of a single string — one
column on `users`, one claim in the access token — and nothing in the system reads a role as anything
else. No permission list, no scope, no per-resource grant.

| Role | What does it allow? |
|---|---|
| `user` | Everything this service serves: register, verify, sign in, refresh, sign out, read your own profile. Nothing here is denied to an ordinary user. |
| `admin` | The same list, plus the administrator bit a downstream service reads off the token. Inside auth-service itself it grants nothing extra — see [what `admin` does not grant](#admin-grants-nothing-inside-this-service). |

### Every account is `user` until an operator says otherwise

**`user` is the default, for every account that exists and every account that ever will.** The role
lives in a `role` column on `users` that is `NOT NULL` with `user` as its default, so the rows already
in the table when the column arrives read `user` without a backfill statement, and every row inserted
afterwards is `user` unless someone deliberately writes something else.

**No flow can produce an account that starts as anything else.** Registration builds the row from the
email and the password hash; an account created through Google is built from the provider's profile
and the fields this service derives from it. Both constructors take a fixed field list with no role in
it, so there is no account type, no signup option and no query parameter that yields an administrator.
A role changes only when someone with database access changes it — the ops step below — and that
change is a promotion of an account that already exists, never the creation of a special one.

### No request can set a role

**Nothing a client sends can put a value in that column.** Every route in the service either reads an
account or mints a token from one; none of them writes the role, and no request struct has a field for
it. The rule is about the class of request rather than about today's route table: if a profile-update
route is ever added, `role` is not a field it may accept, and if an admin-only route is ever added
here, it reads a role from the account row rather than taking one from the request.

| Way in | Can it set a role? | Why not |
|---|---|---|
| `POST /api/auth/v1/register` | **no** | the body is `{email, password}`, decoded into a struct with exactly those fields. An extra `"role":"admin"` is dropped by the decoder before any code sees it — which is why the test for this asserts on the stored row and on the issued token rather than on a `4xx`: there is no rejection to observe, only an absence. |
| `POST …/login`, `…/verify-otp`, `…/refresh` | **no** | each reads the account named by the credentials it was given and mints from that row. The role in a refreshed access token comes from the row as it is at that moment, never from the token that was presented. |
| `GET …/oauth/google/callback`, `POST …/oauth/exchange` | **no** | the provider's profile is `{id, email, name, picture}` and carries no role; an account created this way can only arrive with the column's default. |
| a hand-edited token | **no** | the claim is inside the signed payload. Editing it invalidates the signature, and every verifier — this service and each sibling — rejects the token outright. |
| an operator with database access | **yes** | this is the only writer. It is deliberate, and it is the next section but one. |

**Absence, not rejection, is the mechanism, and it is the stronger one.** A rejected body would mean
a code path that reads a role from outside and decides not to trust it; there is no such code path to
get wrong. A role in this service is only ever read from the row and only ever written by the
database default or by an operator.

### When a role change takes effect

**At the next token issuance, and no later than one access-token lifetime after the row changes.**
`role` is a claim in the access token, written from the row at the moment the token is signed, so a
token issued before the change keeps the old role until it expires. The window is bounded by
`ACCESS_TOKEN_EXPIRY` — `15m` by default (`internal/config/config.go`) — and not by the refresh
token's `168h`, because every refresh re-reads the account row and signs a fresh access token from it
(`internal/service/auth_service.go`).

**The consequence, stated plainly: an access token can carry a stale role until it expires.** In both
directions. A promotion is not felt by its holder until they sign in again or refresh, and a demotion
leaves admin rights live for at most the remaining life of the access token already in that person's
hands.

**That staleness is accepted because every alternative costs more.** A downstream service that wanted
a role it could trust at every instant would have to ask about it on every request — a synchronous
call to auth-service, or a read of a shared store — which turns one service's availability into the
availability of authorization decisions across the platform, adds a hop to every request, and
reintroduces exactly the dependency the token exists to remove. The claim makes delivery the token's
job, and the token is already being delivered. In exchange for that, a change that an operator made
deliberately is visible within one short token lifetime, in a product where a role change is a rare
administrative act rather than a stream of events.

**If a shorter window is ever needed, the levers are global.** There is no per-account kill switch
today: revoking one person's live access tokens would need a revocation list that every verifier
consults, which is the per-request lookup again in a smaller form. Shortening `ACCESS_TOKEN_EXPIRY`
shrinks the window for everyone at the cost of more refreshes — each one a database round-trip that
mints and stores a new refresh token — and rotating the signing key invalidates every token in
circulation at once, refresh tokens included, forcing every user to sign in again. Both are blunt;
neither is per-account; a per-account one is a separate piece of work, not a detail of this shape.

### Seeding the first administrator

**There is deliberately no endpoint that changes a role**, so the first administrator cannot be
created by an administrator. That chicken-and-egg is what settles the mechanism: an ops step against
the database, taken by whoever already holds the credentials it needs.

**The step is a promotion of an account that already exists** — registration is the only thing that
creates accounts, and it creates ordinary users:

1. The person registers through the ordinary flow and (for a password account) verifies their email.
2. An operator runs the statement below, naming that account by email — the identifier an operator
   has, and the one the account is addressed by everywhere else in this service.
3. The operator confirms the result. `UPDATE 1` is the success case; `UPDATE 0` means no account
   matches that email, so check the spelling rather than assuming the promotion happened; and a value
   outside the two roles is **refused by the database** rather than quietly stored — the column carries
   a `CHECK (role IN ('user','admin'))` constraint (`internal/models/user.go`), so `'Admin'`, or any
   other typo, fails the statement instead of writing a third role that every service would then have
   to interpret. The statement cannot half-work: it moves exactly the rows it named, or it moves none
   of them. That the guard belongs to the schema and not to the service is what makes it hold for this
   step in particular — a hand-run `UPDATE` is the one write that bypasses the application entirely,
   which is precisely the path no code of ours could check. `role` is `NOT NULL DEFAULT 'user'`, so a
   table that predates the column comes back from `AutoMigrate` with every existing row reading `user`
   and none of them empty. The `SELECT` that follows is the same statement a later audit will run.
4. The promoted person signs in again — or waits out the access token they already hold — before the
   new role appears in the token they present.

```sql
UPDATE users SET role = 'admin' WHERE email = '<the account email>';

-- Confirm exactly one row moved, and who is an administrator now.
SELECT email, role FROM users WHERE role = 'admin';
```

Inside the compose stack — the project name, file and database are the ones the Makefile and
`services/auth-service/docker-compose.yml` already use:

```bash
docker compose -p smartdrive -f services/auth-service/docker-compose.yml \
  exec postgres psql -U smartdrive -d smartdrive \
  -c "UPDATE users SET role = 'admin' WHERE email = '<the account email>';"
```

Anywhere the database is not the compose one, the identical statement goes through the connection
string the service itself is given — `psql "$DATABASE_URL"`. The connection string stays in the
environment: no credential, and no fragment of one, belongs in this file.

**Promotion and demotion are the same statement** with `'admin'` and `'user'` swapped, and they are
the whole of the role-change story. A demotion takes effect for tokens issued afterwards immediately,
and for tokens already issued within the window described above — so the operator running one should
say so, rather than assume the change has bitten.

**Why not a `BOOTSTRAP_ADMIN_EMAIL` setting, or a CLI command?** A settings-based bootstrap has to
run at startup, against an account that must already exist, and either re-applies on every boot (so
the database never holds the real answer) or applies once and leaves a variable nobody may ever edit
again. A command would be a second way to write a column that one SQL statement already writes, and
it would need the service's configuration and a database connection to do it. The statement is the
smallest thing that works, it is auditable after the fact, and it needs no code, no config and no
release.

### `admin` grants nothing inside this service

**auth-service has no admin-only route, and a call made with an admin token is treated exactly like
the same call made with a `user` token.** The route set is the same for both roles: `/me` returns the
caller's own profile and nothing else, and there is no route that lists accounts, edits another
account, or revokes another account's tokens. A caller learns nothing about anyone but themselves.

**The claim is for other services, and this service is not one of its consumers.** auth-service never
has to trust the claim: `RequireAuth` loads the account row on every authenticated request
(`internal/middleware/auth.go`), so a handler here that needed a fresh role would read the row, not
the token. That is the rule to keep if this ever changes — **inside auth-service, authorization reads
the row; the token is for everyone else.** A route here that gated on its own token's claim would be
the one place in the platform where a role could be stale for a reason nobody wrote down.

**An admin-only route added here would change this section first.** The role boundary is written
down here precisely so that widening it is a visible edit to a specification rather than an
unremarked route in `main.go`.

**The role is not secret from its owner.** It is a field of the account, so it travels in the user
object the API already returns on sign-in, verification, the OAuth exchange, refresh and `/me` — a
client can decide what to render without decoding its own access token. That is a display value and
nothing else: no client decides anything by it, and the profile cache in front of `/me` is keyed to the
same `ACCESS_TOKEN_EXPIRY` window the token has, so seeing a cached copy adds no staleness the token did
not already carry.

### What is deliberately not built: per-resource permissions

**No permission table, no per-resource grants, no roles beyond the two.** The product's only
authorization question that is not already answered by the data is the administrator bit:
event-service asks it to decide who may create an event, and its need is one boolean, not a
capability list. Everything else that looks like authorization in this platform is ownership, and
ownership is already a foreign key — a photo, an event and a face registration all belong to exactly
one account, and that column is the check. (event-service's own README currently disagrees with itself
about whether creating an event is admin-only; that is its decision to settle. What it needs from
here is only that the claim exists and is trustworthy.)

**Two roles are the right size because there is no second question to answer.** A permission model
would need a table of grants, a resolver, a cache in front of that resolver, an endpoint to edit the
grants, and a story for what a stale cache means — five moving parts for a question no client, no
route and no service is asking. The cost of not building it is one claim that fits in a word; the cost
of building it early is a schema and an API that then have to be maintained while the thing they
describe is still a guess.

**The non-goal is not "not yet".** Roles are the unit of authorization in this platform, and adding a
third one is a change to this document before it is a change to code — a role that exists only in a
migration is a role whose boundary no reviewer can see.

### Why the role rides in the token

**A token claim is the only way a downstream service can know a caller's role without calling back to
auth-service for every request.** A service that receives a request sees a bearer token and nothing
else; there is no session, no shared cache of who is who, and no callback that would not put this
service in the request path of every other one. The claim is what makes the role available at the
moment the request is authorized, with no network hop, no shared dependency, and no availability
coupling — and it is why the role is copied into the token at issuance rather than looked up per
request.

**The account row is the source of truth; the claim is a copy with a short shelf life.** The copy can
be up to one `ACCESS_TOKEN_EXPIRY` behind the row, and that staleness is the price of not making every
authorization decision in the platform depend on this service being reachable. Nothing about the
design removes the window — a copy is either fresh or it is fetched, and fetching is the thing being
avoided.

**The claim's exact shape.** `role` is a top-level field in the access token's payload, with the value
`"user"` or `"admin"` — top-level and not inside a nested object, so a service that reads claims can
find it without knowing a structure. It is **absent from refresh tokens**: a refresh token is not
used for authorization, and a claim nobody reads is a claim that will one day be read by mistake. The
shared validator must therefore not require it, or every refresh token would fail validation.

**Three rules bind every verifier**, this service or a sibling, now or later:

- **Treat anything that is not exactly `"admin"` as an ordinary user** — a missing claim, an unknown
  value, a token issued before the claim existed. Failing closed costs an administrator one refusal;
  failing open costs the platform its only authorization boundary.
- **An unknown claim is ignored, not refused.** A verifier that knows nothing of a claim keeps working,
  so adding one never has to be coordinated across every consumer; a verifier that rejected unknown
  claims would make each addition a breaking change.
- **The generator writes only the two values.** A row holding anything else — an operator typo, a
  hand-edited database — is emitted as `user`, so no service ever has to decide what an unrecognized
  value means.

### These rules are pinned by tests

Stating a rule is not the same as keeping one, so the rules above are covered by tests that fail if
any of them changes: a registration body carrying a role must leave the stored row at `user` (register
issues no token, so the row is the whole of that one); an OAuth login and a refresh must each leave the
row and the claim `user` — the refresh test promoting the row and demoting it again between two
refreshes, so what it shows is the claim being re-read from the row each time; a hand-edited `role`
claim must fail signature verification; an account that predates the column must read `user`; and a
seeded administrator's token must carry `role: "admin"`. The seeding procedure here is what those tests
do to their own database, so a change to the procedure is a change to a test.

## Status

Where this service stands against its tracker issues, #49–#71. Legend: **done** = implemented and
covered by a test that fails if the behaviour is removed · **partial** = some of the acceptance
criteria met · **todo** = not started.

| # | Title | Status | Where it stands |
|---|---|---|---|
| 49 | Document auth and identity boundaries | **done** | `README.md` states the scope and the boundary, the token contract a consumer codes against, the probe semantics and the OAuth flow; this document states the roles. Contract facts that lived only in code — the `Claims` shape, the JWKS, the probe bodies — are written down for the first time. |
| 50 | Secure user registration | **partial** | Validation before the hash, bcrypt at cost 12, a unique index on `email`, the hash never serialized, and the one-account-under-a-race case covered by a test. Still open: a lost registration race surfaces the unique violation as a **500** rather than the 409 it is, and the email is never normalized. (A malformed field used to answer 500 too; that is a **400** as of this branch, for the email, the password and the OTP alike — `utils.IsInvalidInput`, `internal/utils/validation.go`.) |
| 51 | Login and credential verification | **done** | One message, `"invalid email or password"`, for an unknown account, a wrong password and an OAuth-only account alike (`internal/service/auth_service.go:290-303`); an unverified account is a 403; the negative cases are covered in `tests/unit/handler_test.go`. |
| 52 | Signed access tokens with stable `user_id` | **done** | Closed on this branch. `sub` plus an explicit `user_id`, `iss`, `aud`, `iat`, `exp`, `jti`, a `kid` in the header matching the published JWKS, and a validator that pins RS256 and requires `exp` and `sub` (`internal/service/jwt_service.go`). `README.md` states the contract and the validator's strictness. |
| 53 | Shared token-validation contract | **partial** | The key set is served at the standard discovery path, every token names the key that signed it, so a verifier selects by `kid` instead of guessing, and the rules a consumer must hold are written down in `README.md`. Still open: no **shared** clock-skew policy — event-service allows 30 seconds, this service and the Python verifier allow none, so the same token can be live for one consumer and expired for another. |
| 54 | Refresh-token lifecycle and revocation | **partial** | Rotation on use, the hash and nothing else stored, revocation checked on the read, expiry enforced, replay and logout covered by tests — and now documented for the first time. Still open: the rotation is not atomic (below), and there is no reuse detection or family revocation. |
| 55 | Logout and active-session invalidation | **done** | Revokes the refresh token, maps a repeat to 401, with refresh-after-logout and double-logout covered — and the cached profile is evicted for every revoked token, from the owner the revoke reads back out of the row it updated (`internal/repository/token_repository.go`). That eviction used to be dead code; it is covered now, including for a token the validator refuses. |
| 56 | Password reset with single-use tokens | **todo** | Not built, deliberately: the plan of record is that password sign-in is removed rather than extended, so a reset flow for a credential being retired is work that may be deleted. The pieces a reset would reuse — the secure-token helper, the OTP TTL/attempt pattern — exist and are unused. |
| 57 | Password and credential security policy | **partial** | bcrypt at cost 12, an 8-character minimum, a 72-byte maximum refused by the validator as a **400** rather than by bcrypt as a 500 (`internal/utils/validation.go`), and tests asserting no plaintext is stored or returned. Still open: the cost is a hardcoded constant rather than configuration, and there is no rehash-on-login path. |
| 58 | Unique identities and DB integrity | **partial** | The unique index on `email` is what makes an account unique, and it is covered under a race. Still open: no normalization, so `Foo@x.com` and `foo@x.com` are two accounts; a unique violation is not mapped to a controlled 409; and the provider/id pair the OAuth lookup reads has no constraint behind it. |
| 59 | Authorization checks for user-owned resources | **partial** | The caller is identified only from a verified token, and `/me` takes no id from the request, so there is no cross-user surface to attack. That is all of it, because this service holds no user-owned resource besides the account itself: there is no profile-update route to authorize, and the service-call story is #70. |
| 60 | Role and permission management | **done** | Closed on this branch. The semantics above were written before the code; the column is `NOT NULL DEFAULT 'user'` with a `CHECK` constraint, the claim rides in access tokens only, and every escalation attempt — a registration body, an OAuth login, a refresh, a hand-edited claim — is pinned by a test. |
| 61 | Rate limiting and abuse protection | **partial** | A fixed-window Redis limiter that runs once per request on every `/v1` route, keyed on the client address the trusted-proxy configuration resolves, with `Retry-After` and the counters exposed, plus the OTP's own 3-attempt/15-minute lockout. Covered now by unit and integration tests that drive it over HTTP, and run unsubstituted — counters cleared between phases — by the smoke group. Still open: the limits are constants rather than configuration, it fails open when Redis is unreachable, and how much "per client" it manages behind the edge is only as true as `TRUSTED_PROXIES` — an entry that no longer matches the proxy silently collapses every caller into one bucket, with nothing reporting it (README). |
| 62 | Account verification flow | **done** | The flow is complete and covered — a crypto/rand 6-digit code, 5-minute TTL, single use, 3 attempts, a resend that resets the counter, and a login that refuses an unverified account — and it is now documented, which was the criterion outstanding. Worth knowing: the code is stored in Redis in clear rather than hashed. |
| 63 | Account deletion and personal-data lifecycle | **todo** | Not built: no route, no soft-delete column and no downstream notification. `RevokeAllForUser` and `DeleteExpired` exist with no callers, which is as far as it got. |
| 64 | Structured audit events | **todo** | Not built — the request logger and the boot lines are all there is. The related leak is closed: a handler's 500 carries a constant body, and readiness never named a dependency (below). |
| 65 | Health, readiness, dependency checks | **done** | Closed on this branch. Liveness touches nothing and always answers 200; readiness probes both stores with a 2-second bound each and answers 503 without naming them; `/health` is the same handler. Covered by unit tests that fail each dependency in turn and an integration test that closes the real pool. |
| 66 | Auth API schema and error contract | **partial** | The route table and the error shape are documented in `README.md` for the first time, and the routes are versioned. Still open: no machine-readable schema (no OpenAPI), and the envelope has two vocabularies — a handler error names its code, a framework-raised one carries the status number. |
| 67 | Unit + integration tests for register/login | **done** | Unit tests over the handlers with mocks, integration tests against a real Postgres and Redis covering duplicate registration, malformed bodies, lockout and the concurrent case, run by CI in the compose test profile with no secrets. The integration half now serves the app `internal/app` assembles — the same one a deployment runs, real `RequireAuth` included — and the smoke group beside it drives the deployment contract over the assembled app; one caveat worth knowing is that the suite owns a separate `smartdrive_test` database. |
| 68 | Token validation and session lifecycle tests | **done** | Closed on this branch. Every rejection path has its own test — expired, malformed, wrong signature, wrong issuer, wrong audience, wrong algorithm, missing subject — plus the header/published-JWKS match, `jti` uniqueness, rotation, replay and logout. |
| 69 | Local dev, secrets, deployment docs | **done** | Closed by this branch: `.env.example` covers every setting the config reads with the reasoning for each, `README.md` carries the routes, the probes, the token contract, the key pair and the two test invocations, and `.dockerignore` keeps the environment file out of the build context. |
| 70 | Service-to-service authentication | **todo** | Not built: no client credentials, no service claim, no mTLS — only user tokens are issued. The mechanism a service identity would build on is already here (a signed token and a published key set), which is why this reads as a design question rather than a hole in the contract. |
| 71 | Concurrent account and credential updates | **partial** | Two paths are guarded atomically: revocation is a conditional `UPDATE … WHERE revoked = false` that reads the owner of the row it updated back with `RETURNING "user_id"` (`internal/repository/token_repository.go:85-99`), and the duplicate-registration race is covered by a test. Still open: nothing else opens a transaction, and refresh is find-then-revoke (below). |

## Deliberate deviations

Everything here is either a choice this branch made and did not undo, or a defect it found and reported
instead of fixing. Each is stated with where it lives, so the next person does not have to find it
again. The first section is the exception: defects this branch **did** fix, written down because the fix
leaves no other trace of what was broken.

### Defects this branch fixed, recorded because nothing else would

**Google sign-in was 500ing on any real database.** `FindByOAuth` queried
`oauth_provider`/`oauth_id` while `AutoMigrate` derived `o_auth_provider`/`o_auth_id` from the model's
field names, so the first call `GoogleOAuthLogin` makes raised `SQLSTATE 42703 column
"oauth_provider" does not exist`. Both ends name those columns explicitly now: `models.User` pins them
with `column:` tags (`internal/models/user.go:33-34`), so `AutoMigrate` creates `oauth_provider` and
`oauth_id`, and the lookup queries them (`internal/repository/user_repository.go:107`). The first fix
corrected only the query, holding the schema change back for a table that might already have migrated;
nothing has ever been deployed, so there was none, and the schema was corrected too. It is written
down here because the defect predates this branch and nothing else records it — a reader of `main`
would never know the OAuth path was broken.

**Logout's cache eviction could never fire.** `internal/handlers/auth_handler.go` read
`c.Locals("userID")` while the middleware writes `"user_id"`, and `/logout` is not behind `RequireAuth`
at all, so on that route nothing was ever put there: the branch was unreachable and the cached profile
survived the logout it was supposed to evict. The fix is one change of source rather than a second
parse — `TokenRepository.Revoke` returns the owner of the row it updated (`UPDATE … RETURNING
"user_id"`), `AuthService.Logout` hands that back, and the handler evicts it. The eviction is now
unconditional for every token that had a row, including the ones the validator refuses; that is the case
the tests in `tests/integration/logout_cache_test.go` and `logout_tokens_test.go` pin.

**The rate limiter counted the proxy, not the client.** It keyed on `c.Request().IP()` with neither
`TrustProxy` nor `ProxyHeader` set in the Fiber config, and behind Caddy every request carries the proxy's
address, so all callers shared ten requests a minute. Verified against the installed fiber v3.5.0 —
`req.go:649-659` consults the proxy header only when `IsProxyTrusted()`, which `req.go:1410-1414` returns
false unless `Config.TrustProxy` is set. `TRUSTED_PROXIES` now names the addresses whose
`X-Forwarded-For` the service believes, `internal/app/app.go` turns that into Fiber's proxy trust with IP
validation on, and `README.md` documents what it decides — including the one way it goes quietly wrong,
a proxy address that a recreation has moved.

**Internal error text was returned to clients.** `internal/handlers/auth_handler.go` passed
`err.Error()` into a 500 body at one site per handler that can fail, and into a 401 on `/v1/refresh` — so
a repository or driver error, whose message is built from the connection config, reached an anonymous
caller. Every internal site answers the constant `internalError` now; `/v1/refresh` classifies the six
refusals the service produces for a token it will not exchange and treats everything else as the fault it
is; and readiness never named a dependency at all. The driver's text is in neither the body nor the logs —
the route and the status are, which is what an operator gets.

### The deviations

- **Refresh rotation is find-then-revoke.** `RefreshToken` (`internal/service/auth_service.go:476-508`)
  reads the stored token, then revokes it. Two concurrent refreshes of one token can each pass the read
  and each mint a pair, and the revoke's error is discarded. The window is small and the consequence is a second live
  pair rather than a broken session, which is why it is reported rather than papered over here.
- **No clock-skew leeway in `ValidateToken`.** `exp` is compared with no allowance for a verifier whose
  clock runs behind the issuer's. The tolerance is not uniform either: **event-service allows 30
  seconds** (`clockLeeway`, `internal/middleware/jwt.go`), **the Python verifier allows none**
  (`services/face-recognition/auth/jwks.py` calls `jwt.decode` without a `leeway`), and so does this
  service — a token expiring in flight is refused by two of the three verifiers and accepted by one.
- **Compose sets six variables nothing reads.** `ENVIRONMENT`, `LOG_LEVEL`, `JWKS_URL`, `OTEL_ENDPOINT`,
  `SERVICE_NAME` and `JWT_SECRET` are in the service's `environment:` block — the first four in the
  `x-go-env` anchor (`services/auth-service/docker-compose.yml:5-9`), the last two beside `PORT` and the
  stores (`:40`, `:44`) — and `config.Load()` reads none of them.
  `ENVIRONMENT` is a sibling of the real `ENV`, which is the one that reaches the code; `JWKS_URL` is a
  verifier's setting — the service that verifies tokens is the one that fetches a key set, and
  event-service reads its own copy of that anchor — so here it is a line nobody consults. `JWT_SECRET`
  is the one worth naming: a secret-shaped setting nothing reads is worse than no setting, because it
  looks like something that is protecting the tokens.
- **Dead code.** `TokenRepository.RevokeAllForUser` and `DeleteExpired`
  (`internal/repository/token_repository.go:112`, `:130`) have no caller. They stay: they are the API
  issues #56 and #63 need, and deleting them would only mean writing them again. Everything else this
  entry used to name has been deleted — `AuthMiddleware.OptionalAuth`, `RateLimiter.APILimit`, the
  `JWKSProvider` re-declared inside `internal/handlers/jwks_handler.go`, and the `Locals("user_id")`
  the middleware wrote that no handler read.
- **`make test` and bare `make test-go` are broken.** They iterate directories that do not exist in this
  tree — the Makefile names `payment-service`, `anti-virus-service` and `services/model`, and root
  `internal/` and `tools/`. Only `make test-go SERVICE=auth-service` works, which is why `README.md`
  documents that form and nothing else.

## Outside this service

Findings that belong to another file, another service or a console, verified here and left alone.

- **The Google console registration must move with `GOOGLE_REDIRECT_URL`.** The callback is now
  `/v1/oauth/google/callback` on the service and `/api/auth/v1/oauth/google/callback` publicly, so the
  console entry registered against the old path no longer matches. Until it is updated, Google bounces
  the browser to a path this service does not serve — and nothing in this repository can detect that,
  because the failure is on the provider's side of the redirect. The environment value and the console
  entry have to change together.
- **The edge cannot reach any service on a fresh `up`.** Root `docker-compose.yml` never attaches the
  `caddy` service to the `smartdrive` network, so the edge lands on `smartdrive_default` while the
  services sit on `smartdrive_smartdrive` and every proxied request answers 502 with `no such host`. One
  line in that file fixes it, and it is outside this branch's scope. The consequence for this branch is
  that the route rename was verified at the service level only: the end-to-end check through a running
  Caddy is blocked, not skipped.
- **event-service's README contradicts itself about who may create an event, and its handler agrees with
  neither half.** On `pr-23-events`, the route table (`README.md:55`) says any authenticated user while
  the ownership rule (`:68`) says an administrator, and the handler that creates the event carries a
  TODO rather than a check — "Check if the user is actually an admin before creating the event"
  (`internal/handlers/events.go`, at the `Create` handler). That was a service with no way to answer the
  question; now that the `role` claim exists it is that service's decision to settle, and what it needs
  from here is only that the claim exists and is trustworthy.
- **Duplicate work in flight.** This branch ports the `kid` header that also exists on `pr-23-events`
  (commit `5ed46dd`). The content is identical, so a merge resolves trivially, but the same change is
  being made in two places and one of them will collapse if that branch lands first. That branch also
  carries a `/jwks` alias beside the discovery path; this one had it too and has now deleted it, so
  the merge is a route table that differs by that line.
- **Cross-service coordination, already done.** The edge-prefix pattern was agreed with the peer session
  working on event-service, so both services now follow *whatever `handle_path` strips must not reappear
  inside the service*; and the `aud` claim this branch added broke the Python consumer until
  `services/face-recognition/auth/jwks.py:349` was given the same `smartdrive` audience to require. The
  second is the shape of every contract change here: a claim nobody reads is free, and a claim a
  verifier is handed becomes required.
