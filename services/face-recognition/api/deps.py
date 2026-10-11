"""FastAPI providers for the singletons a request needs.

Every provider reads ``request.app.state``, which ``main`` wires up once — so a
test substitutes a value by setting it on its own app rather than patching a
module global. Later features add their own provider here as they create the
thing it provides.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, Annotated

from fastapi import Depends, Request
from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession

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


def get_current_user_id(request: Request) -> str:
    """The authenticated user's id: the verified token's ``sub`` claim.

    Empty when verification was bypassed (``AUTH_ENABLED=false``), and a 401
    when the middleware never ran for the request — a route cannot be reached
    without the gate by mounting order alone.
    """
    user_id = getattr(request.state, "user_id", None)
    if user_id is None:
        raise UnauthorizedException("Not authenticated")
    return user_id


ConfigDep = Annotated[Config, Depends(get_config)]
CurrentUserIdDep = Annotated[str, Depends(get_current_user_id)]
EngineDep = Annotated[AsyncEngine, Depends(get_engine)]
FaceEngineDep = Annotated[InferenceEngine, Depends(get_face_engine)]
SessionDep = Annotated[AsyncSession, Depends(get_session)]
