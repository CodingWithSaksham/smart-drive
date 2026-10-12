"""Signing keys for auth-service's RS256 access tokens.

An access token carries ``sub``, ``email``, ``email_verified``, ``exp``, ``iat``
and ``jti`` — no ``iss``, no ``aud``, and no ``kid`` in the header; the ``kid``
exists only in the JWKS document. Verification therefore pins the algorithm to
RS256, requires ``exp``, takes the user id from ``sub``, and never checks an
issuer. Refresh tokens are marked ``type: "refresh"`` and are not access tokens.
"""

from __future__ import annotations

import asyncio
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

    Two things about a cache of *signing keys* are decisions rather than details,
    and both are about what the failure looks like to a caller whose token may be
    perfectly good.

    **A key that is not in the cached document is a miss, and a miss refetches.**
    The TTL alone would leave a rotation invisible for its whole length: the
    document would be fresh, the new ``kid`` would be absent, and every request
    signed with the new key would be answered "invalid token" — a credential
    verdict about a credential that is fine. The refetch is behind a cooldown
    armed before the fetch, so a flood of such requests collapses into one call
    to auth-service instead of one call each.

    **A keyless token against a document holding more than one key is an
    availability failure, not a bad token.** Auth's tokens carry no ``kid``, so
    the key can only be chosen when the document holds exactly one; during a
    rotation overlap it holds two, and there is no way to tell which signed the
    token. The answer is :class:`JWKSUnavailableError` — 503, "try again", which
    is true — rather than a 401 telling the client its token is bad when nothing
    about the token was checked. The next fetch after the overlap ends recovers
    on its own, so this is a window, not a state to be repaired by hand.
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
        self._refetch_after = 0.0
        # Serialises the miss path — see :meth:`_refetch_for`. Constructed here
        # and not bound to a loop: the provider is built by the lifespan inside
        # the running loop, and by tests inside theirs, and asyncio binds a lock
        # to the loop that first waits on it.
        self._refetch_lock = asyncio.Lock()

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

    async def _refetch_for(self, kid: str) -> RSAPublicKey | None:
        """One refetch for a key the cached document does not hold, or ``None``.

        Called on a miss, which is what a rotation looks like from here: the
        signer is using a key this process has not seen, and the cached document
        — still fresh by TTL — will not grow it.

        The lock is held across the fetch, and the look-up is repeated inside it.
        A fetch is a network round trip, and without the lock every request that
        arrives inside it answers from the document the fetch is replacing —
        "invalid token" for tokens signed with the key that is arriving. Holding
        it, those requests wait for the answer and then find the key in the
        document it produced. The cooldown is what applies *after* the lock is
        released: it is armed before the await, so a miss that follows the fetch
        does not start another one — one refetch per rotation, never one per
        token.

        A refetch that cannot reach auth-service raises
        :class:`JWKSUnavailableError`, as :meth:`_fetch` does everywhere else: no
        key was checked, so nothing has been said about the token either way.
        """
        async with self._refetch_lock:
            key = self._keys.get(kid)
            if key is not None:
                return key
            now = time.monotonic()
            if now < self._refetch_after:
                return None
            self._refetch_after = now + _FAILURE_BACKOFF_SECONDS
            await self._fetch()
            return self._keys.get(kid)

    async def get_key(self, kid: str | None) -> RSAPublicKey | None:
        """The key that should have signed the token, or None if no known key can have.

        ``kid`` is absent from every token auth-service issues today, so a
        single-key JWKS is unambiguous and is used as the fallback. A ``kid``
        the cached document does not hold is refetched once — that is what a
        rotation looks like — and only then, still absent, is it a token no known
        key can have signed.

        Raises :class:`JWKSUnavailableError` when the question cannot be answered
        at all: auth-service unreachable, or a keyless token against a document
        holding more than one key.
        """
        now = time.monotonic()
        if not (self._keys and now - self._fetched_at < self._ttl):
            if now < self._fail_until:
                raise JWKSUnavailableError("auth-service is unreachable (backing off)")
            await self._fetch()

        if kid is not None:
            key = self._keys.get(kid)
            return key if key is not None else await self._refetch_for(kid)

        if len(self._keys) == 1:
            return next(iter(self._keys.values()))

        # More than one key and no kid to choose with: an overlapping rotation
        # rather than a bad token. Which of them signed is unknowable here, so
        # the answer is "try again" — and the next fetch after the overlap ends
        # picks the surviving key up on its own.
        raise JWKSUnavailableError(
            f"auth-service's JWKS holds {len(self._keys)} keys and the token carries no kid"
        )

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
