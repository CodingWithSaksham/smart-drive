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


def create_engine(dsn: str) -> AsyncEngine:
    """An engine for ``dsn``, which must name the async driver (psycopg 3)."""
    return create_async_engine(dsn)


def create_session_factory(engine: AsyncEngine) -> async_sessionmaker[AsyncSession]:
    """Sessions on ``engine``.

    ``expire_on_commit=False``: reading an attribute after a commit would
    otherwise emit a lazy refresh, and a lazy refresh outside a greenlet fails
    as ``MissingGreenlet`` instead of quietly issuing a query.
    """
    return async_sessionmaker(engine, expire_on_commit=False)
