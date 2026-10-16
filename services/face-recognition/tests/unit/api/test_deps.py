"""The providers that hand a request the application's own engine and session.

They exist so no route reaches for a module-level engine: each reads
``request.app.state``, which the lifespan fills in and a test can replace per
app. No connection is opened here — an engine is lazy until it is queried, and
a face engine loads its model only when ``initialize`` is called.
"""

from __future__ import annotations

from typing import TYPE_CHECKING

import pytest
from fastapi import FastAPI
from sqlalchemy.ext.asyncio import (
    AsyncEngine,
    AsyncSession,
    async_sessionmaker,
    create_async_engine,
)
from starlette.requests import Request

from api.deps import get_engine, get_face_engine, get_scan_requester, get_session
from indexer.inference import InferenceEngine

if TYPE_CHECKING:
    from collections.abc import AsyncIterator
    from uuid import UUID

pytestmark = pytest.mark.unit

DSN = "postgresql+psycopg://smartdrive:smartdrive@localhost:5432/smartdrive"


class StubScanRequester:
    """The app's queue client, reduced to a callable that sends nothing.

    Nothing in this module sends a message: what is under test is that the
    provider hands a request the app's own object, and a stub is what makes
    "the app's own" checkable without a queue.
    """

    async def __call__(self, user_id: UUID) -> None:
        return None


@pytest.fixture
async def app() -> AsyncIterator[FastAPI]:
    """An app wired the way the lifespan wires it, minus anything that connects."""
    app = FastAPI()
    app.state.engine = create_async_engine(DSN)
    app.state.session_factory = async_sessionmaker(app.state.engine)
    app.state.face_engine = InferenceEngine()
    app.state.scan_requester = StubScanRequester()
    try:
        yield app
    finally:
        await app.state.engine.dispose()


def request_for(app: FastAPI) -> Request:
    """A real Request over a minimal scope: the providers read ``request.app``."""
    return Request(
        {
            "type": "http",
            "app": app,
            "method": "GET",
            "path": "/",
            "headers": [],
            "query_string": b"",
        }
    )


def test_get_engine_returns_the_applications_engine(app: FastAPI) -> None:
    engine: AsyncEngine = get_engine(request_for(app))

    assert engine is app.state.engine


def test_get_face_engine_returns_the_applications_engine(app: FastAPI) -> None:
    """One engine per process, not one per request: the model is the expensive part."""
    engine: InferenceEngine = get_face_engine(request_for(app))

    assert engine is app.state.face_engine


def test_get_scan_requester_returns_the_processes_queue_client(app: FastAPI) -> None:
    """One client per process, for the same reason the engine is one.

    The client is the process's — built by the lifespan and closed with it — so
    what a request is handed has to be that object rather than one built per
    request, which would be a client, a credential resolution and a connection
    pool for every registration.
    """
    requester = get_scan_requester(request_for(app))

    assert requester is app.state.scan_requester


async def test_get_session_yields_a_session_from_the_applications_factory(app: FastAPI) -> None:
    dependency = get_session(request_for(app))

    session: AsyncSession = await anext(dependency)

    assert isinstance(session, AsyncSession)
    # The request is over. Exhausting the generator runs the provider's own
    # cleanup — the session's context manager — and returns.
    with pytest.raises(StopAsyncIteration):
        await anext(dependency)
