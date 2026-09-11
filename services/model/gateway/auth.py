"""
JWT authentication for the gateway.

Validates RS256 access tokens issued by auth-service against its JWKS
endpoint (GET /.well-known/jwks.json). Access tokens carry sub, email,
email_verified, exp, iat, jti — no iss/aud. Refresh tokens carry
type="refresh" and must be rejected. auth-service does not set kid in the
token header, so lookup falls back to the JWKS's single key when absent.
"""

from __future__ import annotations

from typing import Annotated

from fastapi import Depends, HTTPException, Request
from fastapi.security import HTTPAuthorizationCredentials, HTTPBearer
import jwt

from gateway.exceptions import JWKNotFoundError, JWKSUnavailableError
from gateway.validator.auth import AuthClaims
from shared.config import cfg

_UNAUTH = {"WWW-Authenticate": "Bearer"}

# Stateless security scheme instance — standard FastAPI idiom (not a shared
# singleton): parses Authorization, enforces the Bearer scheme, and returns
# None when the header is missing/malformed/non-Bearer. auto_error is off so
# the AUTH_ENABLED bypass below can run before any header validation; the
# enabled path raises 401 with WWW-Authenticate itself.
_bearer_scheme = HTTPBearer(auto_error=False)


async def require_auth(
    request: Request,
    credentials: Annotated[HTTPAuthorizationCredentials | None, Depends(_bearer_scheme)],
) -> AuthClaims:
    """FastAPI dependency: verify the Bearer token and return its claims."""
    if not cfg.auth_enabled:
        # Dev bypass: skip ALL auth handling, including the header check.
        return AuthClaims(sub="", email="", email_verified=False)

    if credentials is None:
        raise HTTPException(401, "Not authenticated", headers=_UNAUTH)

    token = credentials.credentials
    try:
        kid = jwt.get_unverified_header(token).get("kid")
    except jwt.PyJWTError as exc:
        raise HTTPException(401, "Invalid token", headers=_UNAUTH) from exc

    try:
        key = await request.app.state.jwks.get_key(kid)
    except JWKNotFoundError as exc:
        # After a fresh refetch the kid is still absent: the token cannot be
        # validated by any known key, an invalid token, not a server problem.
        raise HTTPException(401, "Invalid token", headers=_UNAUTH) from exc
    except JWKSUnavailableError as exc:
        raise HTTPException(503, "Authentication service unavailable") from exc

    try:
        # Expiry check: verify_exp=True (default, kept explicit) raises
        # ExpiredSignatureError for expired tokens; require=["exp"] raises
        # MissingRequiredClaimError when exp is absent. Both subclass PyJWTError.
        payload = jwt.decode(
            token,
            key,
            algorithms=["RS256"],
            options={"verify_exp": True, "require": ["exp"]},
        )
    except jwt.PyJWTError as exc:
        raise HTTPException(401, "Invalid or expired token", headers=_UNAUTH) from exc

    if payload.get("type") == "refresh":
        raise HTTPException(401, "Refresh token cannot be used for authentication", headers=_UNAUTH)

    if not isinstance(payload.get("sub"), str) or not payload["sub"]:
        raise HTTPException(401, "Token missing subject", headers=_UNAUTH)

    return AuthClaims(
        sub=payload["sub"],
        email=str(payload.get("email", "")),
        email_verified=bool(payload.get("email_verified")),
    )


AuthClaimsDep = Annotated[AuthClaims, Depends(require_auth)]
