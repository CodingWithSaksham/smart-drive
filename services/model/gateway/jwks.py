"""
Async JWKS fetcher for the gateway.

Lazy fetch with a per-kid TTL cache and short failure backoff. Created
once in lifespan.startup and stored on app.state.jwks. Fetches nothing
until the first validation, so the gateway tolerates auth-service
starting later (compose ordering is not guaranteed).
"""

from __future__ import annotations

import base64
import logging
import time

from cryptography.hazmat.primitives.asymmetric import rsa
import httpx

from gateway.exceptions import JWKNotFoundError, JWKSUnavailableError

logger = logging.getLogger(__name__)

_FETCH_TIMEOUT = 3.0  # seconds, per auth-service HTTP call
_FAILURE_BACKOFF = 10.0  # seconds to skip refetches after a failed fetch


def _jwk_to_public_key(jwk: dict) -> rsa.RSAPublicKey:
    n = int.from_bytes(base64.urlsafe_b64decode(jwk["n"] + "=="), "big")
    e = int.from_bytes(base64.urlsafe_b64decode(jwk["e"] + "=="), "big")
    return rsa.RSAPublicNumbers(e, n).public_key()


class JWKSProvider:
    """Fetches and caches the auth-service signing keys by kid."""

    def __init__(self, url: str, ttl: int, client: httpx.AsyncClient | None = None) -> None:
        if not url:
            raise ValueError("JWKS_URL is not configured")
        self._url = url
        self._ttl = ttl

        # Single client, injectable for tests (MockTransport), built eagerly so
        # concurrent cold requests cannot each race one into existence.
        self._client = client or httpx.AsyncClient(timeout=_FETCH_TIMEOUT)
        self._keys: dict[str, rsa.RSAPublicKey] = {}

        self._fetched_at = 0.0
        self._fail_until = 0.0
        self._refetch_after = 0.0

    async def _fetch(self) -> None:
        if time.monotonic() < self._fail_until:
            raise JWKSUnavailableError("auth-service unreachable (backoff)")

        try:
            resp = await self._client.get(self._url)
            resp.raise_for_status()
            keys = {k["kid"]: _jwk_to_public_key(k) for k in resp.json()["keys"]}

        except (httpx.HTTPError, KeyError, TypeError, ValueError) as exc:
            self._fail_until = time.monotonic() + _FAILURE_BACKOFF
            logger.error("JWKS fetch from %s failed: %s", self._url, exc)
            raise JWKSUnavailableError("auth-service unreachable") from exc

        if not keys:
            self._fail_until = time.monotonic() + _FAILURE_BACKOFF
            raise JWKSUnavailableError("JWKS contains no usable keys")

        self._keys = keys
        self._fetched_at = time.monotonic()

    async def get_key(self, kid: str | None) -> rsa.RSAPublicKey:
        """Return the verification key for kid; single-key fallback when kid is None."""
        now = time.monotonic()

        if not (self._keys and now - self._fetched_at < self._ttl):
            if now < self._fail_until:
                raise JWKSUnavailableError("auth-service unreachable (backoff)")
            await self._fetch()  # raises JWKSUnavailableError on failure

        if kid:
            if kid not in self._keys:
                return await self._refetch_and_get(kid)
            return self._keys[kid]

        if len(self._keys) == 1:
            return next(iter(self._keys.values()))

        raise JWKSUnavailableError("ambiguous key set: token carries no kid")

    async def _refetch_and_get(self, kid: str) -> rsa.RSAPublicKey:
        """One refetch for an unknown kid (guards a hypothetical key rotation)."""
        now = time.monotonic()

        if now < self._refetch_after:
            raise JWKNotFoundError(f"kid {kid!r} not in JWKS")

        # Armed before the await so concurrent coroutines collapse into one refetch.
        self._refetch_after = now + _FAILURE_BACKOFF
        await self._fetch()

        if kid not in self._keys:
            raise JWKNotFoundError(f"kid {kid!r} not in JWKS")

        return self._keys[kid]

    async def aclose(self) -> None:
        if self._client:
            await self._client.aclose()
