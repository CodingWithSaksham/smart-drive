# auth-service

Owns accounts, and the tokens that say who someone is. It is the only service that signs those tokens;
every other service verifies them against the public key this one publishes, and none of them read this
database.

**The boundary.** This service owns the account row and the refresh-token row, and nothing else. An
account is an email, an optional password hash, a verified flag, a role, and the Google identity it was
created from; those rows are the source of truth for all of it. Events, photos, face matches and every
other product object belong to the service that serves them, which keeps its own rows and keeps them
private. What crosses between the two is the token — see [the token contract](#the-token-contract) —
and never a shared table.

**Password sign-in is the legacy path here, not the forward one.** The direction of travel is Google
OAuth as the only way in, so the password flow (register → verify → sign in) is documented because it is
what the service does today, not because it is where the product is going. Anything built on top of
this service should assume the OAuth flow: that is the one whose shape survives.

## How a sign-in becomes a token

```
browser                     auth-service                     Google
   │                             │                              │
   ├─ GET …/v1/oauth/google ────►│  set the oauth_state cookie  │
   │◄──── 303 to Google ─────────┤  (CSRF, 5 minutes)           │
   │                                                            │
   ├────────────────────── consent ────────────────────────────►│
   │◄─ 303 …/v1/oauth/google/callback?code=… ───────────────────┤
   │                             │                              │
   ├─ GET …/callback?code=… ────►│  exchange the code ─────────►│
   │                             │◄─ profile {id,email,…} ──────┤
   │                             │  sign the pair, hold it in   │
   │                             │  Redis behind a single-use   │
   │                             │  code bound to a cookie      │
   │◄─ 303 frontend/auth/callback?code=… + binding cookie ──────┤
   │                             │                              │
   ├─ POST …/oauth/exchange ────►│  the code is read-and-deleted│
   │  {code} + binding cookie    │  in one round trip, then the │
   │◄─ {access_token, refresh_token, user} ─────────────────────┤
   │                             │  binding is compared         │
```

**Tokens never ride in a URL.** A redirect that carried them would put them in browser history, in
`Referer` headers and in every access log along the way, so the callback carries a single-use code
instead and the frontend trades it for the pair. The code is worthless without the binding cookie it
was issued with: that cookie is HttpOnly, so a page script cannot read it and a URL cannot leak it, and
the exchange request must send credentials (`fetch(..., {credentials: "include"})`) or the cookie will
not be there at all.

**What happens next is a signature check, not a call back here.** A sibling service receives the access
token, fetches the public key from `/.well-known/jwks.json` (or the `/jwks` alias), and verifies the
signature itself. This service is not in the request path of any other service's requests, which is the
entire point of issuing a token rather than running a session.

**The password flow, for as long as it lasts.** `register` writes the account unverified and emails a
6-digit code; `verify-otp` activates the account and returns the first token pair; `login` checks the
hash and refuses an account that has not verified. A code lives 5 minutes, works once, and is refused
after 3 wrong attempts — `resend-otp` issues a fresh one and resets that counter.

**The service itself is exercised; the process around it is not.** The integration suite and the smoke
group below both serve the app assembled by `internal/app`'s constructor — the one `cmd/api/main.go`
calls — so the routes, the prefixes and the real `RequireAuth` are the ones a deployment serves. What no
test runs is `cmd/api/main.go` itself: opening the stores, calling that constructor and listening.
`package main` is not importable, and the smoke group stops one call short of it, assembling the app
in-process against a real Postgres and Redis rather than starting the binary and talking to it over a
socket.

## Routes

Paths are relative to the public prefix `/api/auth/v1`. The service serves this API under `/v1`, and
Caddy publishes it under `/api/auth` with `handle_path`, which strips that prefix on the way through —
so the same routes answer at `/v1/...` on the port itself, and whatever the edge strips never reappears
inside the service. The root routes sit outside the versioned group and are published at
`/api/auth/healthz`, `/api/auth/ready`, `/api/auth/health`, `/api/auth/jwks` and
`/api/auth/.well-known/jwks.json`.

Both `/v1` groups sit behind the same rate limiter — 10 requests a minute per client, and the limit is
deliberately the same for signing in and for refreshing a token. "Per client" is the whole of what
`TRUSTED_PROXIES` decides behind the edge; see [the configuration section](#trusted_proxies-what-the-rate-limiter-counts).

| Method | Path | Who | What |
|---|---|---|---|
| POST | `/register` | none | create a password account and email a 6-digit verification code |
| POST | `/verify-otp` | none | activate the account and return the first token pair |
| POST | `/resend-otp` | none | email a fresh code to an account that has not verified |
| POST | `/login` | none | password sign-in for a verified account |
| POST | `/refresh` | a refresh token in the body | mint a new pair and revoke the one presented |
| POST | `/logout` | a refresh token in the body | revoke that refresh token |
| GET | `/me` | a bearer access token | the caller's own profile, and nobody else's — or `503` when the account lookup cannot run (see [Errors](#errors)) |
| GET | `/oauth/google` | none | start Google sign-in: set the CSRF state cookie, redirect |
| GET | `/oauth/google/callback` | none — Google redirects here | trade Google's code for a single-use code |
| POST | `/oauth/exchange` | the binding cookie | trade that code for the token pair |
| GET | `/healthz` | none | liveness: is the process serving at all (root route) |
| GET | `/ready` | none | readiness: can this instance serve a request (root route) |
| GET | `/health` | none | the readiness verdict, under the name existing clients poll (root route) |
| GET | `/jwks` | none | the public signing key, which is what event-service fetches (root route) |
| GET | `/.well-known/jwks.json` | none | the same document on the standard discovery path (root route) |

### Errors

Every handler-produced error is one shape: `{"error": "<code>", "message": "<sentence>"}`, where `error`
is a stable name and `message` is for a human. The names in the table above's flows include
`validation_error`, `invalid_otp`, `email_exists`, `invalid_code`, `unauthorized`,
`service_unavailable` and `rate_limit_exceeded`; a 429 also carries `Retry-After`, and both rate-limit
headers are exposed to the browser.

**A credential this service refuses and a dependency this service cannot use are different answers.**
A missing or malformed `Authorization` header, a token this service did not sign, an expired one, or one
naming an account that is gone are all **401**. A lookup that could not run at all — Postgres
unreachable, the pool exhausted — is **503** `service_unavailable`, because a client told 401 would
discard a refresh token that is still good and go and re-authenticate against the thing that is already
broken; event-service's middleware draws the same line for its key store (that service is on the
unmerged `pr-23-events` branch, so its code is not in this tree). The 503 body is a constant: the code,
and nothing about the failure underneath it.

**One exception, and it is worth knowing about:** a failure with no handler behind it — an unmatched
path, or anything the framework raises itself — is rendered by the app-level error handler as
`{"error": "404", "message": "..."}`, with the status number in the code field instead of a name.
Two vocabularies for one field is a wart; unifying them is outstanding.

## Health and readiness

Three routes, two verdicts, and one rule about what a body may say.

| Route | Answers | Checks |
|---|---|---|
| `/healthz` | `200`, always | nothing |
| `/ready` | `200`, or `503` when a dependency cannot be used | Postgres and Redis, 2 seconds each |
| `/health` | the readiness verdict, from the same handler | the readiness checks, again |

**Liveness checks nothing, on purpose.** A liveness probe that fails when a dependency is briefly
unreachable restarts every replica of a service that was working — it turns one dependency's bad minute
into an outage of this one. Whether this instance can serve a request is a different question, and it is
`/ready`'s.

**The readiness body names no dependency.** `{"status":"ok"}` or `{"status":"unavailable"}`, and nothing
else. These routes are unauthenticated, so a body listing Postgres and Redis would tell an anonymous
caller which stores this service keeps and where they are. The failure is logged for the operator
instead — by dependency name and by error *type*, never the error's text, because a driver's message is
built from the connection config and carries hosts, users and sometimes the password.

**`/health` is an alias of readiness, not a third verdict.** It is wired to the same handler as `/ready`,
so the two can never disagree; it exists because clients already poll that name. Both set
`Cache-Control: no-store`, so a proxy cannot cache a `200` that stopped being true a second later.

**The path is preserved and the body is not — a breaking change, and a deliberate one.** `/health` used
to answer `{"status":"healthy","database":"connected","redis":"connected","timestamp":"…"}`, or on
failure the same map with `unhealthy`/`disconnected` and an `error` field carrying the driver's own
text. It now answers `{"status":"ok"}` or `{"status":"unavailable"}` and nothing else: the dependency
names, the timestamp and the error text are all gone, because this route is unauthenticated and those
fields tell an anonymous caller which stores this service keeps, where they are, and what a driver said
about them. A client that reads `status == "healthy"`, or reads any dependency field, has to be updated
— the alias keeps the route answering, not the document it returns. The failure goes to the log instead,
by dependency name and by error *type*.

## Local development

```bash
# from services/auth-service — this first step is not optional
cp .env.example .env
```

**That copy is required, not a convenience.** The compose file declares `env_file: .env`
unconditionally, so without the file `docker compose` refuses to do anything at all — it fails before it
builds anything, with `env file … not found`, rather than with a message about a missing setting.

Signing keys are the next step, because the service exits at startup without them:

```bash
# from services/auth-service — a PKCS#8 private key and its SPKI public half
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out keys/private.pem
openssl rsa -in keys/private.pem -pubout -out keys/public.pem
```

Then bring the stack up:

```bash
# from the repository root — postgres, redis and this service
docker compose -p smartdrive -f services/auth-service/docker-compose.yml up -d
```

The service answers on `http://localhost:8081`, and the two quick checks are
`curl localhost:8081/healthz` and `curl localhost:8081/ready`. The published port is bound to
`127.0.0.1`, so the service is reachable from this host and from nowhere else — the deployed shape goes
through Caddy over the compose network and needs no published port at all. `make up` chains every compose
file in the repository instead, for when you want the whole stack rather than this one.

**The Google flow is not exercised locally by default**, because it needs a real client pair and a
callback registered in the Google console that matches `GOOGLE_REDIRECT_URL` character for character.
The password flow needs no Google account, but the code normally arrives by email — with the placeholder
SMTP settings from `.env.example` it does not arrive at all, while the code the email would have carried
sits in Redis:

```bash
# from the repository root — the address is the key's suffix
docker compose -p smartdrive -f services/auth-service/docker-compose.yml \
  exec redis redis-cli GET otp:you@example.com
```

**Still outstanding: the edge cannot be exercised end to end.** Caddy's `/api/auth/*` route strips the
prefix and the service serves exactly what remains, but on a fresh `up` the edge reaches no service at
all — the root `docker-compose.yml` never attaches `caddy` to the `smartdrive` network, so every proxied
request is a 502 with `no such host`. The rename is verified at the service level; the edge check is
blocked, and `ROADMAP.md` records it under what is outside this service.

## Signing keys

**Two files, two formats, and the parsers are the reason.** The private key is read with
`x509.ParsePKCS8PrivateKey` and the public one with `x509.ParsePKIXPublicKey`, so the private file must
be PKCS#8 (`-----BEGIN PRIVATE KEY-----`) and the public one SPKI (`-----BEGIN PUBLIC KEY-----`). The two
openssl commands above produce exactly that pair. `openssl genrsa` produces the older PKCS#1 header
instead, which the private-key parser will not read — the service fails at startup rather than at the
first sign-in, but the message is about a parse.

**Where the paths point is a container fact, not a host one.** `JWT_PRIVATE_KEY_PATH` defaults to
`./keys/private.pem` and the final image's `WORKDIR` is `/`, so inside the container that resolves to
`/keys/private.pem` — which is what the compose mount `./keys:/keys:ro` is for. The mount is read-only
because nothing in the service writes a key; it reads both at startup and never again.

**The key is published, and every token names the key that signed it.** The JWKS carries the public half
and the header of every issued token carries `kid`, the first 8 bytes of SHA-256 over the DER SPKI key,
base64url-encoded. Both values are computed from the same key, so they match by construction, and a
verifier selects the key by id rather than by trying every key in the document. There is no algorithm
confusion to have: verification pins `alg` to RS256.

**Rotation is a replacement, and it signs everyone out.** The JWKS document carries exactly one key —
there is no older key published beside a new one, and therefore no overlap window — so replacing the
pair and restarting invalidates every token in circulation at once, refresh tokens included, and every
user signs in again. The new `kid` follows from the new key with no configuration at all: change the
files, not a setting.

The key pair under `tests/fixtures/rsa/` is committed on purpose and belongs to the tests. A running
service must never be pointed at it.

## The token contract

Both token types are RS256 JWTs. An access token is what a sibling service authorizes with; a refresh
token is only ever presented back to this service's `/refresh` and `/logout`.

| Claim | Access token | Refresh token | Notes |
|---|---|---|---|
| `sub` | the account UUID | the account UUID | the id event-service reads as the user id — it stays, because tokens already in the wild carry it |
| `user_id` | the same UUID | the same UUID | the same value under the name a consumer that does not want to know about `sub` reads instead |
| `iss` | configured issuer | configured issuer | `JWT_ISSUER`, `auth-service` unless configured |
| `aud` | configured audience | configured audience | `JWT_AUDIENCE`, `smartdrive` unless configured |
| `iat`, `exp` | issuance and expiry | issuance and expiry | 15 minutes and 168 hours by default |
| `jti` | a fresh UUID | a fresh UUID | unique per token; this is not a revocation list |
| `role` | `user` or `admin` | **absent** | authorization only — [`ROADMAP.md`](ROADMAP.md) specifies the semantics |
| `email`, `email_verified` | the account's | empty | the refresh generator fills neither, so a verifier must not read them there |
| `type` | **absent** | `refresh` | load-bearing: this service refuses a refresh token where an access token is expected |

The header of both carries `alg: RS256` and the `kid` described above. `role` is absent from refresh
tokens deliberately — a refresh token is not used for authorization, and a claim nobody reads is a claim
that will one day be read by mistake.

**What a verifier must require.** These are the rules this service holds itself to, and a consumer that
wants the same guarantee has to state them too:

- **Pin the algorithm to RS256.** A verifier that accepts whatever `alg` the token names has handed the
  decision to the token.
- **Require `exp`, and require `sub`.** `exp` is checked by this service's parser and present on every
  token; the library has no "subject must be present" option, so this service checks `sub` by hand and so
  must a consumer.
- **Check `iss` and `aud` against the values the deployment configured.** They are what makes a token
  minted in another environment — a staging issuer, a sibling product's audience — unusable here, and
  they are only checked when the verifier is given something to check them against.
- **Select the signing key by `kid`.** Fetch the JWKS, find the key whose `kid` equals the token header's,
  verify with that one. Falling back to "the only cached key" works exactly until the first rotation.
- **Treat anything that is not exactly `"admin"` as an ordinary user.** A missing claim, an unknown value,
  a token issued before the claim existed: failing closed costs an administrator one refusal, and failing
  open costs the platform its only authorization boundary.

**Still outstanding:** there is no clock-skew leeway in this service, and the platform's tolerance is not
uniform either. A token is refused the instant its `exp` passes, so a verifier whose clock is a couple
of seconds behind the issuer's refuses tokens the issuer still considers live — and how much grace a
consumer allows differs: **event-service allows 30 seconds** (`clockLeeway` in its
`internal/middleware/jwt.go` — that service is on the unmerged `pr-23-events` branch, so the file is not
in this tree), while **the Python verifier allows none**, because `jwt.decode` is
called without a `leeway` (`services/face-recognition/auth/jwks.py`). A token that expires in flight is
therefore accepted by one consumer and refused by the other, and this service refuses it too — anyone
planning around a 30-second grace period is planning around one verifier's behaviour, not the platform's.

### What the validator requires, and what that would cost a live deployment

**The validator requires `iss` and `aud` on both token types, and this service has never been
deployed** — so there is no token population for the stricter rules to refuse, nothing to migrate, and
nobody who has to sign in again. The note is here because the consequence is worth having written down
before the first deploy rather than discovered at one: a deployment that tightened the same validator
over tokens already in circulation would refuse both of them, and the two consequences are different
sizes.

- **Access tokens** signed under the old rules stop working immediately. This one is self-healing: the
  window is bounded by `ACCESS_TOKEN_EXPIRY` — 15 minutes by default — because the client refreshes and
  gets a token that satisfies the new rules.
- **Refresh tokens** signed under the old rules are refused as well, and this is the one that matters
  operationally: `POST /v1/refresh` answers **401** for them, so every signed-in user is forced to
  authenticate again. Someone holding only an old refresh token cannot recover by any means short of
  signing in, and the window is bounded by `REFRESH_TOKEN_EXPIRY` — 168 hours by default.

**The strictness itself is not negotiable, which is why the price is worth naming.** Not requiring the
issuer and the audience is exactly the state issue #52 asked this service to leave; a token that does
not say who minted it and who it is for is a token any other party's key can satisfy. The rules a
consumer has to state are in [the token contract](#the-token-contract) — and no deployment has ever
minted a token, so the bill above is one a live migration would pay and this one does not.

## Configuration

Every setting is in `.env.example`, with the reasoning for the non-obvious ones and the six that
`validate()` requires — `DATABASE_URL`, `SMTP_HOST`, `SMTP_USER`, `SMTP_PASSWORD`, `GOOGLE_CLIENT_ID`
and `GOOGLE_CLIENT_SECRET`. The service refuses to start without those, and names the missing one.
Placeholders are enough for it to boot and serve; a real OAuth round trip needs real Google credentials,
and registration needs a relay that will actually deliver.

**An empty value means the default, not "no check".** `getEnv()` treats a set-but-empty variable as
unset and substitutes the default, so `JWT_AUDIENCE=` does not disable the audience check — it sets the
audience to `smartdrive` and enforces it. An operator who writes that line believing the check is off
would be wrong about what their own service enforces, which is a bad thing to be wrong about.

**Compose's own `environment:` block outranks `.env`** for the settings it names — `PORT`,
`DATABASE_URL`, `REDIS_URL` — and it also sets a `JWT_SECRET` that nothing in this service reads. Those
values live in `docker-compose.yml`; editing them in `.env` changes nothing.

### TRUSTED_PROXIES: what the rate limiter counts

Every `/v1` route is limited to ten requests a minute per client. Which client is a request from is not
self-evident behind the edge: the connection arrives from the Caddy container, so unless the service is
told who it may believe, that container's address *is* the client and all ten requests a minute are
shared by everyone.

`TRUSTED_PROXIES` is that instruction — a comma-separated list of the addresses whose `X-Forwarded-For`
the service accepts, and it **must be set to the reverse proxy's own address** in any deployment behind
one. Read the address off the running container:

```bash
docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' smartdrive-caddy-1
```

**That address is read once, at startup, and a routine recreate invalidates it — silently.** Compose
hands out an address from the network's subnet when it creates a container, so any `docker compose up`
that recreates the proxy — an image bump, a `--force-recreate` — can hand it a different one, and the
entry then matches nothing. **Nothing detects this.** The route stays up, `/ready` keeps answering `200`
(it pings Postgres and Redis, and has no opinion about the proxy), `validate()` only checks that each
entry is an address written in its canonical form, and no log line mentions the trust list. The service
quietly reverts to one shared bucket for every caller, which surfaces as `429`s under load from clients
that should each have had their own ten a minute — and only then.

**This repository does not pin the proxy's address, and the reason is worth stating.** A static
`ipv4_address` needs the `smartdrive` network to declare a fixed subnet, and that declaration has to be
identical in every compose file that defines the network — the root file and the auth-service,
event-service and face-recognition ones. The Makefile brings those files up one at a time under a single
project name, and Compose recreates a network whose configuration differs from the file it is applying,
so one file declaring the subnet without another following it tears the network out from under the
containers already attached to it. The subnet itself is the second problem: a fixed range can collide
with something the host already runs, and Docker then refuses the network outright (`Pool overlaps with
other one on this address space`). Until it is pinned deliberately — in the deployment, with the subnet
recorded in every file that defines the network — the trust list is an environment fact an operator
owns: re-read it after any recreation of the proxy, restart this service when it changes, and never set
it once from the running container and treat it as settled.

The failure is the safe one, and it is worth knowing which: a stale entry is an empty trust list, so
callers go back to sharing the proxy's bucket. It never starts believing an address that is not in the
list, so a pin that drifts into another container's address is the one case worth avoiding — which is
another reason not to write a range.

**Empty means trust nobody, and that is the default.** Nothing fails open: an environment that upgrades
without setting it keeps the behaviour it already had — every caller sharing one bucket — and none of
them can talk their way out of it, because a header from an untrusted address is discarded rather than
read. The failure is a limiter that is far tighter than intended, which shows up as a `429` under load
and not as a missing control.

Two kinds of entry stop the service rather than being dropped quietly, and the reason is the same one:
what they cost is silence. One that is neither an IP address nor a CIDR range is a typo, and a typo the
server skips is a trust list shorter than the one that was written. An address not in its reduced form
— `2001:DB8::1` for `2001:db8::1` — is worse: the server files each entry under the string it was
written as and looks it up canonically, so the entry is matched by nothing, ever. Both are refusals to
boot instead.

**Name the proxy's address, never the network it sits on.** `172.x.0.0/16` — the compose subnet — looks
like the convenient form and is the wrong one. The Docker bridge *gateway* sits inside that range, and a
caller on the host reaches this container from the gateway, so trusting the range trusts the one caller
that got to the service without passing the proxy at all — and that caller writes its own
`X-Forwarded-For`. For the same reason `docker-compose.yml` publishes the service's port on loopback
only, which closes the direct path from off-host callers.

A range is still accepted, and startup says so in the log rather than refusing: a single address written
in CIDR form (`172.20.0.2/32`) is legitimate and means nothing of the kind, so the warning fires only
when the range covers more than the address it was written from.

## Tests

```bash
# from the repository root — postgres, redis and the whole suite, as CI runs it
docker compose -p smartdrive -f services/auth-service/docker-compose.yml \
  --profile test run --rm --build auth-test
```

That is the invocation in `.github/workflows/ci.yml`, and it is the one to copy: the compose service
passes `DATABASE_URL` and `REDIS_URL` to the container itself, so nothing has to be set up on the host.
The integration half needs both — it talks to a real Postgres and a real Redis, resets them between
tests, and owns a separate `smartdrive_test` database so a run cannot write the development one. Redis
goes to logical database 1 for the same reason: `FLUSHDB` must not reach the development keys in db 0.

```bash
# from the repository root — the service assembled from a deployment's environment
docker compose -p smartdrive-auth-smoke -f services/auth-service/docker-compose.yml \
  --profile smoke run --rm --build auth-smoke
```

The smoke group is not another way to run the same tests, and it is not about the binary either. What it
covers is the deployment contract: it calls the real `config.Load()` over a realistic environment — the
six settings `validate()` refuses to start without, the signing-key paths, the stores — and then serves
what `app.New` assembles from it. `tests/integration` builds its config by hand, so nothing there ever
runs `Load()`; a service that cannot read its own environment is the failure a deploy actually sees, and
this is the group that reproduces it. It then drives the token contract through the real route table:
login → `/me` → refresh → logout, the three probes, and a JWKS round trip that verifies a token the
service issued against the key the same service publishes, selected by `kid`. Two users are seeded
directly — registration is not exercised here, because the OTP it sends needs a mail catcher this stack
has no room for and the password-and-OTP path is on its way out.

The app itself lives in `internal/app`, assembled by the constructor `cmd/api/main.go` calls. That is
what makes this group and the integration half able to serve the real thing rather than a second copy of
it — a route, a prefix or a middleware order that changes there changes both.

It skips unless `SMOKE_TEST` is set, which only the `auth-smoke` service sets — that is what keeps
`go test ./...` inside `auth-test`, which compiles this package too, passing. `--build` is not optional:
without it the run tests the previous image. The stack keeps its own compose project, so its Postgres
volume, its logical Redis database (db 2) and its containers are separate from the test run's.

```bash
# from the repository root — the same command on the host
make test-go SERVICE=auth-service
```

Without a `SERVICE` the target walks every service and two directories that no longer exist, so pass
one. On the host nothing supplies the two variables the integration tests need, and what happens when
they are unset is not the same in every file: `tests/integration/auth_flow_test.go` **fails rather than
skips** (`startPostgres` returns the error, `newTestEnvTrusting` turns it into `t.Fatalf`, `:181`),
while both tests in `tests/integration/health_test.go` skip (`t.Skip`, `:31` and `:125`). Export a
pair that can reach a Postgres and a Redis, or add `-short` to run what needs neither.

Stdlib `testing` for the assertions, with `testify` mocks of the `internal/interfaces` contracts for the
unit half; the handlers are driven through `httptest` on a Fiber app the unit tests assemble themselves,
route by route, which is what keeps a handler test about its handler. The integration half serves the app
`internal/app` builds — the one a deployment runs — and wires it to the real stores, so what it proves is
the routes, the prefixes, the middleware and the repository queries rather than the mocks that stand in
for them. The smoke group substitutes nothing but the environment: the real `Load()`, the real
constructor, the real stores.

### Fuzz targets

Three native fuzz targets in `tests/unit/fuzz_test.go` fuzz the request surface in-process, against the
service layer's interface and no database: every body-taking endpoint (`FuzzInputTakingEndpointsNeverAnswerAServerFault`,
asserting a malformed body is never answered with a 5xx), the `Authorization` header through `RequireAuth`
(`FuzzRequireAuthHeaderIsNeverAFault`, asserting a header that is not a token this service signed is a
401 and never a panic, whatever the user store behind the middleware answers — the 503 a store that
cannot answer produces is pinned by the plain test beside it, since the token it needs is minted per
run), and the OAuth callback's `code`, `state` and state cookie
(`FuzzOAuthCallbackRedirectIsPinned`, asserting the exchange is reached only after the state check and
that the redirect never leaves the configured frontend origin).

`go test` runs each target's seed corpus under `tests/unit/testdata/fuzz/` as ordinary tests, which is
all CI does — `-fuzz` is opt-in and unbounded, so it is not part of the suite. Run one out of band,
bounded, when a target is worth exploring:

```bash
# from services/auth-service — 30s of input generation for one target, then a report
go test ./tests/unit/ -fuzz FuzzOAuthCallbackRedirectIsPinned -fuzztime 30s
```

A failing input is written to `tests/unit/testdata/fuzz/<target>/` and should be committed with the fix:
that file is then a permanent regression case, run by CI like every other seed. Running a target without
`-fuzz` also re-runs everything the corpus holds, so a fix is verified by the input that found the bug.
