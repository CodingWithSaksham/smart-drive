"""FastAPI providers for the singletons a request needs.

Every provider reads ``request.app.state``, which ``main`` wires up once — so a
test substitutes a value by setting it on its own app rather than patching a
module global. Later features add their own provider here as they create the
thing it provides.
"""

from __future__ import annotations

from typing import Annotated

from fastapi import Depends, Request

from auth.exceptions import UnauthorizedException
from config import Config


def get_config(request: Request) -> Config:
    """The configuration this app was started with."""
    return request.app.state.config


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
