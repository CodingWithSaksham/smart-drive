"""Signing keys for auth-service's RS256 access tokens.

An access token carries ``sub``, ``email``, ``email_verified``, ``exp``, ``iat``
and ``jti`` — no ``iss``, no ``aud``, and no ``kid`` in the header; the ``kid``
exists only in the JWKS document. Verification therefore pins the algorithm to
RS256, requires ``exp``, takes the user id from ``sub``, and never checks an
issuer. Refresh tokens are marked ``type: "refresh"`` and are not access tokens.

Both shapes a rotation takes end in the same place — a second look at the
document, once, behind a cooldown. A token that names a key the cached document
does not hold misses it. A token that names nothing, which is every token Auth
issues, cannot miss: the signer has moved to a key this process has not seen, and
the only symptom is that the document's one key does not verify the signature.
Either way the document is fetched once more and the token looked at again
against what came back, rather than the rotation being spent as a 401 for the
rest of the cached document's life.
"""

from __future__ import annotations

import asyncio
import logging
import time
from typing import TYPE_CHECKING, Any, cast

import httpx
import jwt
from jwt.algorithms import RSAAlgorithm
from jwt.exceptions import (
    ExpiredSignatureError,
    InvalidKeyError,
    InvalidSignatureError,
    InvalidTokenError,
)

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


def _same_key(left: RSAPublicKey | None, right: RSAPublicKey | None) -> bool:
    """Whether two keys are the same key, by material rather than by object.

    Every fetch rebuilds the keys from the document, so the object a refetch
    hands over is never the object the cache held before it: object identity
    would read a document that has not changed as a new answer and spend a
    verification on it.
    """
    if left is None or right is None:
        return left is right
    return left.public_numbers() == right.public_numbers()


class JWKSProvider:
    """Fetches and caches auth-service's signing keys.

    One instance per process, held on ``app.state.jwks`` — the middleware and
    every test read it from there, so a test hands over its own provider instead
    of patching module state. Nothing is fetched until the first token arrives,
    which lets the service start before auth-service does.

    Three things about a cache of *signing keys* are decisions rather than
    details, and all three are about what the failure looks like to a caller
    whose token may be perfectly good.

    **A token the cached document cannot verify refetches it, once.** The TTL
    alone would leave a rotation invisible for its whole length: the document
    would be fresh, the signer would have moved to a key that is not in it, and
    every request signed with that key would be answered "invalid token" — a
    credential verdict about a credential that is fine. The failure has two
    shapes and one mechanism. A ``kid`` the document does not hold is a miss; a
    key that does not verify the token is what a rotation looks like to a token
    carrying no ``kid`` at all, which is every token auth-service signs. Both end
    in one refetch and a second verification against the document it brings, and
    the refetch is behind a cooldown armed before the fetch, so a flood of
    unverifiable tokens — a rotation's, or an attacker's forged signatures —
    collapses into one call to auth-service per cooldown instead of one call each.

    **A cache that has aged out is refetched once for a whole burst.** The stamp
    that says how old the document is moves only when a fetch succeeds, so every
    request that evaluates the staleness check while the first refetch is in
    flight reads the same stale cache. One lock covers both fetch paths and the
    decision is taken inside it, so those requests wait for the fetch that is
    already running and read the document it brought, instead of each starting a
    GET of its own — which, against an auth-service that is slow or down, is a
    burst's worth of requests all held to the client timeout.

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
        # Serialises every fetch — the stale cache and the refetch a failed
        # verification leads to. Constructed here and not bound to a loop: the
        # provider is built by the lifespan inside the running loop, and by tests
        # inside theirs, and asyncio binds a lock to the loop that first waits on
        # it.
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

    def _select_key(self, kid: str | None) -> RSAPublicKey | None:
        """The key in the cached document that could have signed a token with this kid.

        Only called with a document that has been fetched and holds at least one
        key. Raises :class:`JWKSUnavailableError` for a keyless token against a
        document holding several: none of them can be preferred over the others,
        so nothing about the token has been checked and it is unknown rather than
        bad.
        """
        if kid is not None:
            return self._keys.get(kid)

        if len(self._keys) == 1:
            return next(iter(self._keys.values()))

        raise JWKSUnavailableError(
            f"auth-service's JWKS holds {len(self._keys)} keys and the token carries no kid"
        )

    async def _refresh_if_stale(self) -> None:
        """One fetch for a cache that is empty or has aged out, for everyone waiting on it.

        The staleness test outside the lock is only there to keep the common path
        off it; the answer is taken inside, where a request that lost the race
        finds the document the winner just fetched. Without that, the age is all
        the check can see — and it moves only when a fetch succeeds — so every
        request that arrives while the first refetch is in flight starts a GET of
        its own.

        Raises :class:`JWKSUnavailableError` while a failed fetch's backoff is
        running: the keys were unreadable a moment ago, and one request per caller
        asking again is the flood the backoff exists to stop.
        """
        now = time.monotonic()
        if self._keys and now - self._fetched_at < self._ttl:
            return

        async with self._refetch_lock:
            now = time.monotonic()
            if self._keys and now - self._fetched_at < self._ttl:
                return
            if now < self._fail_until:
                raise JWKSUnavailableError("auth-service is unreachable (backing off)")
            await self._fetch()

    async def _refetch_once(
        self, kid: str | None, rejected: RSAPublicKey | None
    ) -> RSAPublicKey | None:
        """One refetch for a token the cached document cannot answer, or ``None``.

        Called on a miss — the token names a key the document does not hold — and
        on a failed verification, where ``rejected`` is the key that failed it.
        Both are what a rotation looks like from here: the signer is using a key
        this process has not seen, and the cached document — still fresh by TTL —
        will not grow it.

        The lock is held across the fetch, and the look-up is repeated inside it.
        A fetch is a network round trip, and without the lock every request that
        arrives inside it answers from the document the fetch is replacing —
        "invalid token" for tokens signed with the key that is arriving. Holding
        it, those requests wait for the answer and then find the key in the
        document it produced: the look-up below serves the one that named a
        missing ``kid``, and a key that came back different from the rejected one
        serves the one that named nothing. The cooldown is what applies *after*
        the lock is released: it is armed before the await, so a failure that
        follows the fetch does not start another one — one refetch per rotation,
        never one per token.

        A refetch that cannot reach auth-service raises
        :class:`JWKSUnavailableError`, as :meth:`_fetch` does everywhere else: no
        key was checked, so nothing has been said about the token either way.
        That holds on the failed-verification path too — the answer stays "the
        keys could not be read", which a caller renders as "try again" rather
        than as an invalid-token verdict nothing here established.
        """
        async with self._refetch_lock:
            key = self._select_key(kid)
            if key is not None and not _same_key(key, rejected):
                return key
            now = time.monotonic()
            if now < self._refetch_after:
                return None
            self._refetch_after = now + _FAILURE_BACKOFF_SECONDS
            await self._fetch()
            return self._select_key(kid)

    async def get_key(
        self, kid: str | None, *, rejected: RSAPublicKey | None = None
    ) -> RSAPublicKey | None:
        """The key to verify a token with, refetching once if the cache has nothing better.

        ``kid`` is absent from every token auth-service issues today, so a
        single-key JWKS is unambiguous and is used as the fallback. A ``kid`` the
        cached document does not hold is a miss, and a miss refetches once — only
        then, still absent, is it a token no known key can have signed.

        ``rejected`` is the key this token has already failed verification
        against, handed back by the caller because nothing in the token can say
        so. A cached document holding exactly one key says nothing about whether
        that key is still the current one, and a token that names no key has no
        other symptom of a rotation than its own failed verification; asking again
        with that key asks for the document's answer *now*, refetching it if it
        has not moved since. Without this the rotation is answered "invalid token"
        for the document's whole TTL — the credential verdict about a credential
        that is fine that the refetch above exists to prevent.

        Returns ``None`` when no key the document holds can have signed the token.
        On the second look that is also what a signature that is simply wrong
        gets: one refetch, bounded by the same cooldown as a rotation's, so that
        no key verifying a token costs one call to auth-service per cooldown
        rather than one call per unverifiable token. The other edge of that
        bound, stated rather than discovered later: a caller with no credentials
        at all can keep the cooldown armed by sending one unverifiable token per
        window, and a rotation landing inside the window is then not picked up
        until the staleness refresh — which never consults the cooldown — goes
        out. That is the exposure the miss path has always had for a token naming
        an unknown key, it costs the rotation minutes rather than the document's
        whole lifetime, and a second cooldown for this path would buy a shorter
        window at the price of two policies to reason about where one mechanism
        was the point.

        Raises :class:`JWKSUnavailableError` when the question cannot be answered
        at all: auth-service unreachable, or a keyless token against a document
        holding more than one key.
        """
        await self._refresh_if_stale()

        key = self._select_key(kid)
        if key is not None and not _same_key(key, rejected):
            return key
        return await self._refetch_once(kid, rejected)

    async def aclose(self) -> None:
        await self._client.aclose()


def _claims_if_signed_by(token: str, key: RSAPublicKey) -> dict[str, Any] | None:
    """The claims of a token this key verifies, or ``None`` if this key did not sign it.

    ``None`` is left to the caller because it is the one failure that is about the
    *key* rather than the token: another key may verify it, and the caller knows
    which keys have been looked at already. Everything else is the token's own
    problem — expired, an algorithm that is not allowed, unreadable — and is
    answered here, since no key will change it.
    """
    try:
        return jwt.decode(
            token,
            key,
            algorithms=["RS256"],
            options={"verify_exp": True, "require": ["exp"]},
        )
    except InvalidSignatureError:
        return None
    except ExpiredSignatureError as exc:
        raise UnauthorizedException("Token has expired") from exc
    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc


async def verify_access_token(token: str, provider: JWKSProvider) -> dict[str, Any]:
    """The claims of a valid access token; raises ``UnauthorizedException`` otherwise.

    ``JWKSUnavailableError`` travels up instead: no key was checked, so nothing
    has been said about the token itself — including when it comes from the
    second attempt below, whose refetch is the thing that could not reach
    auth-service.

    A signature the key does not match is the one failure worth a second look,
    and it gets exactly one: the provider refetches the document for it (see
    :meth:`JWKSProvider.get_key`), which is how a rotation reaches a token that
    names no key at all. Expiry and a disallowed algorithm are the token's own
    problems, and no key will change either.
    """
    try:
        kid = jwt.get_unverified_header(token).get("kid")
    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc

    key = await provider.get_key(kid)
    claims: dict[str, Any] | None = None
    # At most two attempts: the key the cached document offers, and — if it does
    # not verify the token — the key one refetch brings.
    for _ in range(2):
        if key is None:
            break
        claims = _claims_if_signed_by(token, key)
        if claims is not None:
            break
        key = await provider.get_key(kid, rejected=key)

    if claims is None:
        raise UnauthorizedException("Invalid authentication token")

    if claims.get("type") == "refresh":
        raise UnauthorizedException("Refresh tokens cannot be used as access tokens")

    if not isinstance(claims.get("sub"), str) or not claims["sub"]:
        raise UnauthorizedException("Token has no subject")

    return claims
