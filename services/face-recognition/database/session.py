"""The async engine and the session factory built on it.

Both are made once per process — by the API's lifespan, by the worker's
entrypoint — and reached through ``app.state`` rather than an import, so a test
swaps a database by setting its own app's state instead of patching a module
global.

``create_async_engine`` is lazy: it opens no connection until something is
queried, so an engine can be built before the database is reachable.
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


def create_engine(dsn: str) -> AsyncEngine:
    """An engine for ``dsn``, which must name the async driver (psycopg 3).

    ``connect_timeout`` is passed through to libpq, so a connection attempt is
    bounded at :data:`CONNECT_TIMEOUT_SECONDS` rather than waiting on the
    operating system's own timeout — see that constant for why.
    """
    return create_async_engine(dsn, connect_args={"connect_timeout": CONNECT_TIMEOUT_SECONDS})


def create_session_factory(engine: AsyncEngine) -> async_sessionmaker[AsyncSession]:
    """Sessions on ``engine``.

    ``expire_on_commit=False``: reading an attribute after a commit would
    otherwise emit a lazy refresh, and a lazy refresh outside a greenlet fails
    as ``MissingGreenlet`` instead of quietly issuing a query.
    """
    return async_sessionmaker(engine, expire_on_commit=False)
