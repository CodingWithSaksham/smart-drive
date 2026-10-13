# Readiness: what each process reports, and how

This service runs as two processes from one image: the API (`uvicorn main:app`)
and the worker (`worker.py`). They answer the same question — *can this process
do its job right now?* — in two different ways, because only one of them can be
asked that question over a socket. This document is the contract on both, and
`tests/unit/api/test_health.py` pins the API half of it.

## The API — asked over HTTP

Two endpoints, both served without a token:

| Endpoint | Answers | Checks | Body |
|---|---|---|---|
| `GET /healthz` | `200`, always | nothing | `{"status": "ok"}` |
| `GET /ready` | `200` when every check passes, `503` otherwise | the model is loaded; the database can be used | `{"status": ..., "checks": {"model": bool, "database": bool}}` |

**`/healthz` is liveness and reaches nothing.** It reads no singleton, opens no
connection and loads nothing, so a database that is down, a model that never
loaded and an object store that is unreachable are all states in which this
process is still alive. That is the point: a liveness probe that fails on a
dependency has a supervisor kill a process that was only waiting for that
dependency.

**`/ready` is readiness and reports on what the lifespan built.** The face
model is loaded during startup (`initialize()`), so until that returns every
registration would fail and "running" is not yet "ready"; the database's engine
is lazy — creating it opens nothing — so whether it can be used at all is a
question only a round-trip answers. That round-trip asks for the `vector`
extension rather than for a heartbeat: this service shares networks with
deployments whose own postgres carries the same user, password and database
name, and an instance that answers without the extension accepts every
registration and fails the first write — reachable, and not ready. Both checks
run on every request and both are reported, so a process with two broken
dependencies says so once rather than one at a time, and no verdict is
remembered: a dependency that recovers is reported ready on the next probe
rather than after a restart.

**Both are unauthenticated**, and that is why neither body carries more than the
verdict. They are members of `UNAUTHENTICATED_PATHS` in `auth/middleware.py`
(membership is by exact path, so nothing routed below them inherits the
exemption); a probe holds no token and could hold none, since one that had to
authenticate could only report on the auth path. Nothing either one renders is
a credential, a connection string, a host name, a user or a word about the model
beyond whether it is loaded — the failure behind a `503` is precisely where all
of those would otherwise leak, and it is reduced to `false`.

Exact also means exact in spelling. `/ready/`, `//ready` and `/Ready` are not
members of that set, and the gate runs before routing, so they answer `401`
rather than `404` or a redirect. It fails safe — the probe stays out of
rotation — but a probe configured with a trailing slash is told it has an
authentication problem when what it has is a path typo, so configure the path
exactly as it is written above.

## The worker — no probe endpoint, one scrape port

**The worker runs no HTTP server that anything probes.** It has no routes, it
serves no `/healthz` and no `/ready`, and no orchestrator ever asks it a
question — those are the API process's routes rather than its own. What a
deployment has instead:

* **It logs its readiness once, at startup**, after the face model has loaded —
  the same event the API's `/ready` reports, in the form a process with no probe
  has: a line in the log.
* **It exits non-zero when the model cannot load.** A worker that started with a
  broken model would poll the queue and either acknowledge jobs it cannot
  process — losing faces with no error anywhere — or fail every one of them
  into the redrive path. Stopping at startup leaves the messages on the queue,
  where a fixed worker finds them.
* **Its readiness is therefore process-level**, not request-level: the process
  is either running with a loaded model, or it is not running at all. Nothing
  takes a worker in and out of rotation — a supervisor restarts it.

**It does bind one port, and it is not a probe.** `worker_metrics_port`
(9100 by default) serves `GET /metrics` for a scraper, through the metrics
client's own one-thread server rather than a web framework. It exists because
the counters that describe what the worker is *doing* — jobs received, results
published, retries, dead-letter events — are bound inside this
process, so the API's `/metrics` cannot report them: it would be reporting the
numbers of a process that has never consumed a message. Prometheus scrapes both
targets.

Queue lag is not among these counters and never was worth being: real SQS
publishes `ApproximateAgeOfOldestMessage` on the queue itself, continuously and
whether or not this process is running, so alarm on that attribute rather than
on anything here. (LocalStack 3.0 does not implement it — measured, it answers
`InvalidAttributeName` — so that alarm belongs to the deployment's own queue and
cannot be exercised against the test stack.)

A port that will not bind is logged at `CRITICAL` and the worker starts
anyway, which is the opposite of the model's rule above and deliberate: a port
conflict costs the deployment its numbers, while refusing to start would cost it
the photographs.

**Its paths mean nothing, and that is worth saying out loud.** The metrics
client's handler answers *every* path with the exposition, measured: `/`,
`/healthz`, `/ready` and anything else all return `200` and the metrics. That
includes the window before the model has loaded, since the port is bound first.
So this is not a readiness endpoint and nothing should point a health check at
it: a check that did would be told a worker without a model is healthy. It is a
scrape target and nothing else.

The API's two probes say nothing about the worker and the worker answers nothing
for the API: they are separate processes with separate dependencies, and one
being ready is not evidence for the other.

## Configuration is not a readiness state

`config = Config()` runs while `config` is imported, and `main` imports it. A
configuration this service cannot run with — a missing required setting, a
match tolerance out of range — therefore stops the process *at startup*, before
there is a server to answer `/ready` or a worker to poll a queue. There is no
"unready" answer to a broken configuration and no endpoint that could give one;
what a deployment sees is a container that exits. This is why the API's
readiness checks name dependencies and not settings.

## What is deliberately not checked

Object storage is not part of either probe. A bucket that cannot be reached
fails the job that needed the photo — a bounded, per-job failure with a retry
and redrive policy (`docs/contracts.md`) — rather than the process, and a probe
that took a process out of rotation over it would take out the registrations
that never touch a bucket.

**auth-service is not part of either probe, deliberately.** Its signing keys are
fetched lazily — not at startup — and cached for 300 seconds (`auth/jwks.py`),
so a process that has never fetched them reports `200` here while refusing every
authenticated request with a `503` whose body says authentication is
unavailable; after a fetch, an auth-service outage shows up only once that cache
expires. Readiness here means *this process's own dependencies can be used*, not
*every service it calls is up*: an auth-service outage is answered per request,
with a `detail` that names it, instead of taking every face-recognition instance
out of rotation at once.
