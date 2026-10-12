"""The async engine and the session factory built on it.

Both are made once per process — by the API's lifespan, by the worker's
entrypoint — and reached through ``app.state`` rather than an import, so a test
swaps a database by setting its own app's state instead of patching a module
global.

``create_async_engine`` is lazy: it opens no connection until something is
queried, so an engine can be built before the database is reachable.

Two ceilings are set here, and both are this module's business because this is
the one place an engine is built: how long a connection attempt may take and how
long a statement may run. Neither is per call site — an unreachable database and
a query that never returns are the same problem seen twice, and a caller that has
to remember to bound its own statement is one that will not. Both are libpq
connection options, so the driver applies them for every statement on every
connection and nothing can opt out by accident.
"""

from __future__ import annotations

from sqlalchemy.ext.asyncio import (
    AsyncEngine,
    AsyncSession,
    async_sessionmaker,
    create_async_engine,
)

# libpq waits indefinitely for a connection unless it is told otherwise, and a
# host that accepts and then stays silent is not a refused connection but a
# hung one: the OS will not give up for minutes. Every user of an engine waits
# there — a request session, the worker, and the readiness probe, which owes a
# load balancer an answer rather than silence — so the ceiling lives here, at
# the one place an engine is built, rather than in whichever caller noticed.
# Three seconds matches the JWKS fetch's own ceiling in ``auth.jwks`` and is far
# above a database on the same network, which connects in milliseconds. libpq
# enforces a two-second floor: 1 is read as 2.
CONNECT_TIMEOUT_SECONDS = 3

# The same ceiling for a statement, and for the same reason: a query that never
# returns holds whatever is awaiting it — a request, a job, the readiness probe
# — and nothing else in this service bounds one. libpq takes it as a connection
# option, so it is set here rather than at each call site, and it covers every
# statement the engine runs including the ones the driver issues itself. The
# value is a backstop rather than a limit anyone should meet: the slowest
# statement this service has is a pgvector search over the embedding index,
# which is milliseconds at any size that fits in this database, so a deployment
# that ever sees this fire has a lock, a plan or a load problem rather than a
# query that legitimately takes fifteen seconds. Migrations build their own
# engine (``migrations/env.py``) and are deliberately not bounded by it: an
# index build may take as long as it takes.
STATEMENT_TIMEOUT_SECONDS = 15


def create_engine(
    dsn: str, *, statement_timeout_seconds: int = STATEMENT_TIMEOUT_SECONDS
) -> AsyncEngine:
    """An engine for ``dsn``, which must name the async driver (psycopg 3).

    Both ceilings are passed through to libpq, so a connection attempt is
    bounded at :data:`CONNECT_TIMEOUT_SECONDS` and any statement at
    ``statement_timeout_seconds`` — see those constants for why. The statement
    timeout is a parameter so that a caller with a genuinely slow statement can
    raise it, and so that a test can lower it far enough to watch it fire.

    ``pool_pre_ping`` is on, and it is the fix for the failure this engine used
    to hand out. A pooled connection can die while it sits idle — the database
    restarts, a failover moves it, something in between drops it — and without a
    check it is handed to the next caller, which fails on it: a 500 for a
    request, a 503 from ``/ready``, and the pool keeps the corpse until
    something else evicts it. Measured against this deployment's PostgreSQL 16,
    with the pool holding a connection whose backend has been terminated: the
    next checkout fails with ``OperationalError`` (``AdminShutdown``) with the
    check off, and with it on the same checkout replaces the connection and
    succeeds. The cost is one round trip when the connection is *alive*, measured
    at +0.18 ms per checkout on a local socket (2.37 ms → 2.55 ms over sixty
    checkouts) — the price of not serving an error that has nothing to do with
    the request.

    ``pool_recycle`` is deliberately *not* set, and the reasoning is the
    measurement above rather than an oversight. Its job is to close a connection
    old enough that something upstream may have dropped it, which is the same
    population pre-ping already catches — and its correct value is the idle
    timeout of whatever sits between this service and the database, which
    nothing here can see: both compose files point straight at the pgvector
    container, and no pooler is in front of it. A number guessed at that
    boundary is either larger than the real timeout, and therefore useless, or
    smaller, and therefore closing healthy connections on a schedule for no
    reason. The day a deployment puts a pooler or an idle-timeout in front of
    this database, ``pool_recycle`` belongs here set below that timeout.
    """
    return create_async_engine(
        dsn,
        pool_pre_ping=True,
        connect_args={
            "connect_timeout": CONNECT_TIMEOUT_SECONDS,
            "options": f"-c statement_timeout={statement_timeout_seconds * 1000}",
        },
    )


def create_session_factory(engine: AsyncEngine) -> async_sessionmaker[AsyncSession]:
    """Sessions on ``engine``.

    ``expire_on_commit=False``: reading an attribute after a commit would
    otherwise emit a lazy refresh, and a lazy refresh outside a greenlet fails
    as ``MissingGreenlet`` instead of quietly issuing a query.
    """
    return async_sessionmaker(engine, expire_on_commit=False)
