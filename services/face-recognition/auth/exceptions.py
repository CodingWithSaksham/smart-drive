"""Failures the auth layer raises, in the shapes its callers render."""

from fastapi import HTTPException, status


class UnauthorizedException(HTTPException):
    """401 with the Bearer challenge.

    The middleware renders it into a response itself (a middleware runs outside
    FastAPI's exception handlers); a route dependency may raise it directly and
    let the usual handler do the same.
    """

    def __init__(self, detail: str = "Unauthorized") -> None:
        super().__init__(
            status_code=status.HTTP_401_UNAUTHORIZED,
            detail=detail,
            headers={"WWW-Authenticate": "Bearer"},
        )


class JWKSUnavailableError(Exception):
    """auth-service's signing keys could not be fetched or read.

    A server-side failure rather than a bad token — the token may well be valid
    — so callers answer 503 instead of 401.
    """
