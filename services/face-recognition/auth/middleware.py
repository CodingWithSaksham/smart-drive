"""The Bearer-token gate in front of every route.

Verification happens here, once per request, and what it establishes is left on
``request.state.user_id`` for the route's dependencies to read. The gate's two
inputs — the configuration and the JWKS provider — are taken from ``app.state``,
so an app decides both by wiring them up.
"""

from __future__ import annotations

from typing import TYPE_CHECKING

from fastapi.responses import JSONResponse
from starlette.middleware.base import BaseHTTPMiddleware

from .exceptions import JWKSUnavailableError, UnauthorizedException
from .jwks import verify_access_token

if TYPE_CHECKING:
    from collections.abc import Awaitable, Callable

    from fastapi import Request, Response

# Served without a token. Membership is by exact path, so nothing nested under
# an exempt path inherits the exemption. The two probes are here because the
# thing that calls them — an orchestrator's liveness check, a load balancer's
# readiness check — holds no token and could hold none: a probe that has to
# authenticate can only report on the auth path. `/metrics` is here for the same
# reason: Prometheus scrapes inside the network and carries no Bearer token,
# and a metrics endpoint that has to authenticate is one nothing scrapes.
#
# Adding a member is a security decision nothing here can measure the width of:
# the tests assert containment rather than equality, so that the next task can
# extend this set without editing them, and a path added by mistake therefore
# leaves every test green. What limits the damage is the route behind it — the
# every route under `/faces` takes `CurrentUserIdDep` and refuses an empty id on
# its own — so a path whose handler carries no user dependency of its own must
# not be listed here. `/metrics` passes that test on its own terms: what it
# renders is aggregate counters, and its labels are a closed vocabulary of
# failure categories rather than anything a caller names (see `observability`).
# Whether the public edge should proxy it is a separate question from whether the
# application may serve it without a token; the deployment owns the first.
UNAUTHENTICATED_PATHS: frozenset[str] = frozenset({"/healthz", "/ready", "/metrics"})


def _bearer_token(request: Request) -> str:
    """The token from ``Authorization: Bearer <token>``, or a 401-shaped exception."""
    authorization = request.headers.get("Authorization")
    if not authorization:
        raise UnauthorizedException("Authorization header is missing")

    scheme, _, token = authorization.partition(" ")
    if scheme.lower() != "bearer" or not token:
        raise UnauthorizedException("Authorization header must be a Bearer token")

    return token


class AuthMiddleware(BaseHTTPMiddleware):
    async def dispatch(
        self, request: Request, call_next: Callable[[Request], Awaitable[Response]]
    ) -> Response:
        config = request.app.state.config
        if not config.auth_enabled or request.url.path in UNAUTHENTICATED_PATHS:
            # No token was checked, so there is no user; the empty id keeps
            # "bypassed" distinct from "the gate never ran".
            request.state.user_id = ""
            return await call_next(request)

        try:
            token = _bearer_token(request)
            claims = await verify_access_token(
                token, request.app.state.jwks, audience=config.jwt_audience
            )
        except UnauthorizedException as exc:
            return JSONResponse(
                status_code=exc.status_code,
                content={"detail": exc.detail},
                headers=exc.headers,
            )
        except JWKSUnavailableError:
            return JSONResponse(
                status_code=503, content={"detail": "Authentication is unavailable"}
            )

        request.state.user_id = claims["sub"]
        return await call_next(request)
