"""FastAPI providers for the singletons a request needs.

Every provider reads ``request.app.state``, which ``main`` wires up once — so a
test substitutes a value by setting it on its own app rather than patching a
module global. Later features add their own provider here as they create the
thing it provides.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Annotated
from uuid import UUID

from fastapi import Depends, Request
from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession

from api.signup import ScanRequester
from auth.exceptions import UnauthorizedException
from config import Config
from indexer.inference import InferenceEngine

if TYPE_CHECKING:
    from collections.abc import AsyncIterator


def get_config(request: Request) -> Config:
    """The configuration this app was started with."""
    return request.app.state.config


def get_engine(request: Request) -> AsyncEngine:
    """The process-wide async engine the lifespan built onto ``app.state``."""
    return request.app.state.engine


async def get_session(request: Request) -> AsyncIterator[AsyncSession]:
    """A session for this request, closed when the request ends.

    Nothing is committed on the way out: a write commits itself (see
    ``database.repositories``), so a handler that reports success has a durable
    row rather than a pending one, and a handler that raises leaves nothing
    half-applied.
    """
    async with request.app.state.session_factory() as session:
        yield session


def get_face_engine(request: Request) -> InferenceEngine:
    """The process-wide engine the lifespan built and initialized.

    One engine per process: loading dlib's detector and weights costs far more
    than a request, and a model loaded per request would be a new copy of the
    same bytes each time.
    """
    return request.app.state.face_engine


def get_current_user_id(request: Request) -> UUID:
    """The authenticated user's id: the verified token's ``sub`` claim, as a UUID.

    A 401 when there is no identity to hand over — the middleware never ran for
    this request, the gate was bypassed, or the token's ``sub`` is not something
    this service can write against. Verification being skipped
    (``AUTH_ENABLED=false``) leaves the request without a user rather than with a
    fabricated one, so a route that needs an id is refused there too: the
    alternative is an embedding stored under a made-up user.

    The parse lives here rather than in each route because this is where a
    ``sub`` becomes an identity — past this point nothing has to think about
    what a token's subject might be.
    """
    user_id = getattr(request.state, "user_id", None)
    if not user_id:
        raise UnauthorizedException("Not authenticated")
    try:
        return UUID(user_id)
    except ValueError as exc:
        raise UnauthorizedException("The token carries no user id") from exc


def get_scan_requester(request: Request) -> ScanRequester:
    """The process's send-only queue client: one registration, one scan request.

    Built by the lifespan and closed with it, so this hands over the client the
    process is already holding rather than opening a connection per request —
    and the flow's use of it is a single ``send_message``, which is all the API
    does with a queue: the worker owns the consuming half of the same queue.
    """
    return request.app.state.scan_requester


ConfigDep = Annotated[Config, Depends(get_config)]
CurrentUserIdDep = Annotated[UUID, Depends(get_current_user_id)]
EngineDep = Annotated[AsyncEngine, Depends(get_engine)]
FaceEngineDep = Annotated[InferenceEngine, Depends(get_face_engine)]
ScanRequesterDep = Annotated[ScanRequester, Depends(get_scan_requester)]
SessionDep = Annotated[AsyncSession, Depends(get_session)]
