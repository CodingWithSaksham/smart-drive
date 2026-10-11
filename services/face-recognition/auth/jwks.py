"""Signing keys for auth-service's RS256 access tokens.

An access token carries ``sub``, ``email``, ``email_verified``, ``exp``, ``iat``
and ``jti`` — no ``iss``, no ``aud``, and no ``kid`` in the header; the ``kid``
exists only in the JWKS document. Verification therefore pins the algorithm to
RS256, requires ``exp``, takes the user id from ``sub``, and never checks an
issuer. Refresh tokens are marked ``type: "refresh"`` and are not access tokens.
"""

from __future__ import annotations

import logging
import time
from typing import TYPE_CHECKING, Any, cast

import httpx
import jwt
from jwt.algorithms import RSAAlgorithm
from jwt.exceptions import ExpiredSignatureError, InvalidKeyError, InvalidTokenError

from .exceptions import JWKSUnavailableError, UnauthorizedException

if TYPE_CHECKING:
    from cryptography.hazmat.primitives.asymmetric.rsa import RSAPublicKey

logger = logging.getLogger(__name__)

_FETCH_TIMEOUT_SECONDS = 3.0
_FAILURE_BACKOFF_SECONDS = 10.0
_DEFAULT_TTL_SECONDS = 300.0


def _verification_key(jwk: dict[str, Any]) -> RSAPublicKey:
    """A JWKS entry is public — pyjwt's return type covers private keys too."""
    return cast("RSAPublicKey", RSAAlgorithm.from_jwk(jwk))


class JWKSProvider:
    """Fetches and caches auth-service's signing keys.

    One instance per process, held on ``app.state.jwks`` — the middleware and
    every test read it from there, so a test hands over its own provider instead
    of patching module state. Nothing is fetched until the first token arrives,
    which lets the service start before auth-service does.
    """

    def __init__(
        self,
        url: str,
        *,
        ttl: float = _DEFAULT_TTL_SECONDS,
        client: httpx.AsyncClient | None = None,
    ) -> None:
        self._url = url
        self._ttl = ttl
        # Injectable so tests can drive it with an httpx.MockTransport.
        self._client = client or httpx.AsyncClient(timeout=_FETCH_TIMEOUT_SECONDS)
        self._keys: dict[str, RSAPublicKey] = {}
        self._fetched_at = 0.0
        self._fail_until = 0.0

    async def _fetch(self) -> None:
        try:
            response = await self._client.get(self._url)
            response.raise_for_status()
            keys: dict[str, RSAPublicKey] = {
                jwk["kid"]: _verification_key(jwk) for jwk in response.json()["keys"]
            }
        except (httpx.HTTPError, InvalidKeyError, KeyError, TypeError, ValueError) as exc:
            self._fail_until = time.monotonic() + _FAILURE_BACKOFF_SECONDS
            logger.error("JWKS fetch from %s failed: %s", self._url, exc)
            raise JWKSUnavailableError("auth-service's JWKS could not be read") from exc

        if not keys:
            self._fail_until = time.monotonic() + _FAILURE_BACKOFF_SECONDS
            raise JWKSUnavailableError("auth-service's JWKS holds no keys")

        self._keys = keys
        self._fetched_at = time.monotonic()

    async def get_key(self, kid: str | None) -> RSAPublicKey | None:
        """The key that should have signed the token, or None if no known key can have.

        ``kid`` is absent from every token auth-service issues today, so a
        single-key JWKS is unambiguous and is used as the fallback.
        """
        now = time.monotonic()
        if not (self._keys and now - self._fetched_at < self._ttl):
            if now < self._fail_until:
                raise JWKSUnavailableError("auth-service is unreachable (backing off)")
            await self._fetch()

        if kid is None and len(self._keys) == 1:
            return next(iter(self._keys.values()))
        return self._keys.get(kid)

    async def aclose(self) -> None:
        await self._client.aclose()


async def verify_access_token(token: str, provider: JWKSProvider) -> dict[str, Any]:
    """The claims of a valid access token; raises ``UnauthorizedException`` otherwise.

    ``JWKSUnavailableError`` travels up instead: no key was checked, so nothing
    has been said about the token itself.
    """
    try:
        kid = jwt.get_unverified_header(token).get("kid")
    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc

    key = await provider.get_key(kid)
    if key is None:
        raise UnauthorizedException("Invalid authentication token")

    try:
        claims = jwt.decode(
            token,
            key,
            algorithms=["RS256"],
            options={"verify_exp": True, "require": ["exp"]},
        )
    except ExpiredSignatureError as exc:
        raise UnauthorizedException("Token has expired") from exc
    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc

    if claims.get("type") == "refresh":
        raise UnauthorizedException("Refresh tokens cannot be used as access tokens")

    if not isinstance(claims.get("sub"), str) or not claims["sub"]:
        raise UnauthorizedException("Token has no subject")

    return claims
