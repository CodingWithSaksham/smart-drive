"""The providers that hand a request the application's own engine and session.

They exist so no route reaches for a module-level engine: each reads
``request.app.state``, which the lifespan fills in and a test can replace per
app. No connection is opened here — an engine is lazy until it is queried.
"""

from __future__ import annotations

from types import SimpleNamespace
from typing import TYPE_CHECKING

import pytest
from fastapi import FastAPI
from sqlalchemy.ext.asyncio import (
    AsyncEngine,
    AsyncSession,
    async_sessionmaker,
    create_async_engine,
)

from api.deps import get_engine, get_session

if TYPE_CHECKING:
    from collections.abc import AsyncIterator

pytestmark = pytest.mark.unit

DSN = "postgresql+psycopg://smartdrive:smartdrive@localhost:5432/smartdrive"


@pytest.fixture
async def app() -> AsyncIterator[FastAPI]:
    """An app wired the way the lifespan wires it, minus anything that connects."""
    app = FastAPI()
    app.state.engine = create_async_engine(DSN)
    app.state.session_factory = async_sessionmaker(app.state.engine)
    try:
        yield app
    finally:
        await app.state.engine.dispose()


def request_for(app: FastAPI) -> SimpleNamespace:
    """As much of a Request as these providers look at: they read ``app.state``."""
    return SimpleNamespace(app=app)


def test_get_engine_returns_the_applications_engine(app: FastAPI) -> None:
    engine: AsyncEngine = get_engine(request_for(app))

    assert engine is app.state.engine


async def test_get_session_yields_a_session_from_the_applications_factory(app: FastAPI) -> None:
    dependency = get_session(request_for(app))

    session: AsyncSession = await anext(dependency)

    assert isinstance(session, AsyncSession)
    await dependency.aclose()
