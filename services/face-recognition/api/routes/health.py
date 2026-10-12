"""The two probes a supervisor and a load balancer ask: liveness and readiness.

They answer opposite questions, and telling them apart is the whole design.

``/healthz`` is liveness — *is this process running?* It is deliberately
dependency-free: it reads nothing off ``app.state``, opens no connection and
loads nothing, because a liveness probe that fails on a dependency invites a
supervisor to kill a process that was only waiting for that dependency, turning
one unreachable database into a restart loop.

``/ready`` is readiness — *can this process serve a request right now?* It
reports on the singletons the lifespan built and answers 503 until each one can
be used. The two it names are the two a request cannot do without:

* the face model, which the lifespan loads at startup — until that returns,
  every registration would fail, so "running" is not yet "ready";
* the database, whose engine is lazy and opens nothing until it is queried
  (see ``database.session``), so whether it can be used at all is a question
  only a round-trip answers — and one that asks for this service's ``vector``
  extension, because a database that answers without it is not one this service
  can write to.

It builds nothing of its own — everything it checks is already on ``app.state``
— so what it reports is the state a real request meets.

Neither body carries more than the verdict. Both probes are served without a
token (see ``UNAUTHENTICATED_PATHS`` in ``auth.middleware``), so whatever they
render is public, and the failure behind a 503 is exactly where a connection
string, a host name, a user or a password would otherwise leak: a failed check
is reported as ``false`` and nothing else.

What is *not* checked here is as deliberate as what is. Object storage is not a
readiness dependency — a bucket that cannot be reached fails the job that
needed it, not the process, and a probe that took the process out of rotation
over it would take out the registrations that never touch a bucket. Nor is
configuration: ``config = Config()`` runs while ``config`` is imported, so a
configuration this service cannot run with stops it before there is a server to
answer at all. That distinction is written down in ``docs/readiness.md``,
together with the worker's own answer, which is not an HTTP one.
"""

from __future__ import annotations

import logging

from fastapi import APIRouter, Response
from fastapi.responses import JSONResponse
from sqlalchemy import text

# Imported at runtime on purpose: FastAPI resolves a route's annotations when it
# builds the app, so these aliases in a type-checking block would leave every
# parameter unresolved.
from api.deps import EngineDep, FaceEngineDep  # noqa: TC001

logger = logging.getLogger(__name__)

router = APIRouter(tags=["health"])


@router.get(
    "/healthz",
    summary="Liveness probe",
    description="Answers 200 whenever this process is running, and checks nothing to do so: "
    "no database, no model, no object storage. Unauthenticated.",
    responses={
        200: {"description": "The process is running. This says nothing about its dependencies."}
    },
)
async def healthz(response: Response) -> dict[str, str]:
    """The process is up, stated without touching anything the process depends on."""
    response.headers["Cache-Control"] = "no-store"
    return {"status": "ok"}


@router.get(
    "/ready",
    summary="Readiness probe",
    description="Answers 200 once the face model has loaded and the database answers as one this "
    "service can use — its `vector` extension installed — and 503 "
    "until then, naming which check failed. Unauthenticated, and never cached: every "
    "request probes again and every response carries `Cache-Control: no-store`. The body "
    "carries no credential, connection string or model detail.",
    responses={
        200: {"description": "Every dependency can be used; a request may be sent here now."},
        503: {
            "description": "At least one dependency cannot be used, named in `checks`. The "
            "process is healthy but out of rotation until it recovers."
        },
    },
)
async def ready(engine: EngineDep, face_engine: FaceEngineDep) -> JSONResponse:
    """Every readiness check, run and reported — never the first failure alone.

    A probe that returned at the first broken dependency would report one at a
    time, so an operator fixing them by hand would watch the process stay 503
    with a different story on each request. Both are checked, every time: no
    verdict is remembered between requests, so a dependency that recovers is
    reported ready on the very next probe rather than after a restart.
    """
    checks = {
        "model": face_engine.is_initialized,
        "database": await _database_is_usable(engine),
    }
    is_ready = all(checks.values())
    return JSONResponse(
        status_code=200 if is_ready else 503,
        content={"status": "ok" if is_ready else "unavailable", "checks": checks},
        # A 200 here is only true for as long as the dependencies stay usable,
        # and nothing in the response says when it stops being. A cache that
        # stored it would hand a load balancer a verdict that outlives its
        # cause — the same failure as remembering it in this process.
        headers={"Cache-Control": "no-store"},
    )


async def _database_is_usable(engine: EngineDep) -> bool:
    """One round-trip that asks PostgreSQL for the extension this service needs.

    Reachable is a weaker question than usable, and the difference is not
    hypothetical: this service shares a network with other deployments whose
    postgres carries the same user, password and database name, so a bare
    ``SELECT 1`` cannot tell that instance from the one embeddings are written
    to. The index is a ``vector`` column, so a database without the extension
    accepts the connection, answers the ping, and fails the first write — which
    is exactly the state a readiness probe exists to keep out of rotation. One
    query answers both halves: the row exists only where the server is answering
    *and* the extension is installed.

    An unreachable host, a refused connection and a statement the server rejects
    are one answer to a probe — not ready — and none of them may escape as a 500
    from the probe itself. The failure's own text is rendered nowhere: it names
    the host, the user and sometimes the password, and this body is public.

    What the log gets instead is the failure's type, and only that. Without it,
    every reason this check can fail is one word in one response — an
    ``AttributeError`` from the wrong object sitting on ``app.state`` and a
    database that is genuinely down both read as ``"database": false`` — and an
    operator has nothing to tell a deployment fault from a probe bug.
    """
    try:
        async with engine.connect() as connection:
            result = await connection.execute(
                text("SELECT 1 FROM pg_extension WHERE extname = 'vector'")
            )
            return result.scalar() == 1
    except Exception as exc:
        logger.warning("readiness: the database check failed with %s", type(exc).__name__)
        return False
