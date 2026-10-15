# auth-service roadmap

auth-service is the identity service of the platform: it registers accounts, verifies email, signs the
access and refresh tokens every other service trusts, and publishes the public half of its signing key
as a JWKS. Clients reach it through Caddy at `/api/auth/*`.

This document records the decisions the code cannot state by itself — what was chosen, what was
rejected, and what the choice costs. It is deliberately the same shape as the sibling event-service
roadmap: someone who has read one should be able to read the other.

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
   matches that email, so check the spelling rather than assuming the promotion happened. The `SELECT`
   that follows is the same statement a later audit will run.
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
object the API already returns on sign-in, verification, refresh and `/me` — a client can decide what
to render without decoding its own access token. That is a display value and nothing else: no client
decides anything by it, and the profile cache in front of `/me` is keyed to the same
`ACCESS_TOKEN_EXPIRY` window the token has, so seeing a cached copy adds no staleness the token did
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
- **An unknown claim is ignored, not refused.** Servers that predate the claim keep working, which is
  why adding it needed no coordinated release; a verifier that rejected unknown claims would have made
  it a breaking change.
- **The generator writes only the two values.** A row holding anything else — an operator typo, a
  hand-edited database — is emitted as `user`, so no service ever has to decide what an unrecognized
  value means.

### These rules are pinned by tests

Stating a rule is not the same as keeping one, so the rules above are covered by tests that fail if
any of them changes: an escalation attempt through each way in the table — a registration body
carrying a role, an OAuth login, a refresh — must leave the row and the issued claim untouched, a
hand-edited `role` claim must fail signature verification, an account that predates the column must
read `user`, and a seeded administrator's token must carry `role: "admin"`. The seeding procedure here
is what those tests do to their own database, so a change to the procedure is a change to a test.
