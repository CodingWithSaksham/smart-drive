"""Signing keys for auth-service's RS256 access tokens.

An access token carries ``sub``, ``email``, ``email_verified``, ``exp``, ``iat``,
``jti``, ``iss`` and ``aud``, and its header names the key that signed it: a
``kid``, the id the JWKS document publishes for that key. Verification therefore
pins the algorithm to RS256, requires ``exp`` and the audience it is asked for,
takes the user id from ``sub``, and never checks an issuer — the ``iss``
auth-service stamps is ignored here, the ``aud`` is the claim the two services
have to agree on, and naming one makes it required of every token. Refresh
tokens are marked ``type: "refresh"`` and are not access tokens; one is refused
here whatever it carries, so access tokens are the only tokens this service ever
verifies, and a lifetime stated for access tokens bounds everything it sees.

Both shapes a rotation takes end in the same place — a second look at the
document, once, behind a cooldown. A token that names a key the cached document
does not hold misses it. A token that names nothing is tried against every key
the document holds: an RS256 signature verifies under at most one public key, so
the candidates can only identify the signer, never accept a token the signer's
own key would reject. When none of them verifies, the document is fetched once
more and the token looked at again against what came back, rather than the
rotation being spent as a 401 for the rest of the cached document's life.
"""

from __future__ import annotations

import asyncio
import logging
import time
from typing import TYPE_CHECKING, Any, cast

import httpx2 as httpx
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


def _same_key(left: RSAPublicKey, right: RSAPublicKey) -> bool:
    """Whether two keys are the same key, by material rather than by object.

    Every fetch rebuilds the keys from the document, so the object a refetch
    hands over is never the object the cache held before it: object identity
    would read a document that has not changed as a new answer and spend a
    verification on it. Both sides are elements of the candidate lists
    :func:`_same_keys` walks, which hold the document's keys and nothing else.
    """
    return left.public_numbers() == right.public_numbers()


def _same_keys(left: list[RSAPublicKey], right: list[RSAPublicKey]) -> bool:
    """Whether two candidate sets hold the same keys, by material rather than by object.

    The generalisation of :func:`_same_key` to a token that names no key, whose
    candidates are every key in the document: a refetch that brought back the
    document a caller already looked at is not a new answer. Treating it as one
    would spend a second verification on the same keys, and — worse — hand the
    same answer to a request waiting behind the fetch that is meant to bring a
    different one.
    """
    if len(left) != len(right):
        return False
    unmatched = list(right)
    for key in left:
        for index, candidate in enumerate(unmatched):
            if _same_key(key, candidate):
                del unmatched[index]
                break
        else:
            return False
    return True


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
    shapes and one mechanism. A ``kid`` the document does not hold is a miss; no
    key in the document verifying the token is what a rotation looks like to a
    token that names no key at all — the shape of every access token signed
    before auth-service began stamping a ``kid``, for the rest of its lifetime.
    Both end in one refetch and a second verification against the document it
    brings, and the refetch is behind a cooldown armed before the fetch, so a
    flood of unverifiable tokens — a rotation's, or an attacker's forged
    signatures — collapses into one call to auth-service per cooldown instead of
    one call each.

    **A cache that has aged out is refetched once for a whole burst.** The stamp
    that says how old the document is moves only when a fetch succeeds, so every
    request that evaluates the staleness check while the first refetch is in
    flight reads the same stale cache. One lock covers both fetch paths and the
    decision is taken inside it, so those requests wait for the fetch that is
    already running and read the document it brought, instead of each starting a
    GET of its own — which, against an auth-service that is slow or down, is a
    burst's worth of requests all held to the client timeout.

    **A token that names no key is tried against every key the document holds.**
    The header's ``kid`` is what identifies the signer, and auth-service stamps
    it into every token it signs; a token naming none is identified by what
    verifies its signature instead, each candidate tried in turn and the first
    that verifies it taken as the signer. The path is not vestigial and must not
    be folded into the look-up above: it answers the access tokens minted before
    auth-service started stamping a ``kid``, for the rest of their lifetime, and
    it is what keeps a document mid-rotation answerable to a token that names
    nothing. A document holding two keys — what a rotation overlap looks like —
    is answered like any other, and there is no question to ask about which key
    signed the token, because an RS256 signature verifies under at most one
    public key. More candidates means more chances to *reject* a forgery, never
    fewer, so this cannot accept anything a single-key document would refuse.
    :class:`JWKSUnavailableError` is left for what is still true of it: a
    document that cannot be read, or that holds no keys at all.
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
            # The type is named and nothing else is rendered — not the exception,
            # whose own text is where a host name or a credential lives, and not
            # the URL, which can carry a credential in its userinfo and a token in
            # its query. The diagnosis a caller needs survives both omissions: the
            # error raised below says what could not be read, in text this service
            # wrote, and the failing stage is named by the exception's type.
            logger.error("JWKS fetch failed (%s)", type(exc).__name__)
            raise JWKSUnavailableError("auth-service's JWKS could not be read") from exc

        if not keys:
            self._fail_until = time.monotonic() + _FAILURE_BACKOFF_SECONDS
            raise JWKSUnavailableError("auth-service's JWKS holds no keys")

        self._keys = keys
        self._fetched_at = time.monotonic()

    def _candidate_keys(self, kid: str | None) -> list[RSAPublicKey]:
        """The cached keys that could have signed a token carrying this kid.

        A token naming a key gets that key alone, or no candidate at all when the
        document does not hold it. A token naming nothing gets every key in the
        document, because nothing in the token can narrow the field and the
        signature is what decides — which is what answers the access tokens
        signed before auth-service stamped a ``kid``, and any other token that
        carries none.

        Only called with a document that has been fetched and holds at least one
        key, so a keyless token always has at least one candidate.
        """
        if kid is None:
            return list(self._keys.values())

        key = self._keys.get(kid)
        return [] if key is None else [key]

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
        self, kid: str | None, rejected: list[RSAPublicKey]
    ) -> list[RSAPublicKey]:
        """One refetch for a token the cached document cannot answer, or nothing.

        Called on a miss — the token names a key the document does not hold — and
        on a failed verification, where ``rejected`` is the candidate set the
        caller has already tried. Both are what a rotation looks like from here:
        the signer is using a key this process has not seen, and the cached
        document — still fresh by TTL — will not grow it.

        The lock is held across the fetch, and the look-up is repeated inside it.
        A fetch is a network round trip, and without the lock every request that
        arrives inside it answers from the document the fetch is replacing —
        "invalid token" for tokens signed with the key that is arriving. Holding
        it, those requests wait for the answer and then find the key in the
        document it produced: the look-up below serves the one that named a
        missing ``kid``, and candidates that came back different from the
        rejected ones serve the request that named nothing. The cooldown is what
        applies *after* the lock is released: it is armed before the await, so a
        failure that follows the fetch does not start another one — one refetch
        per rotation, never one per token. While it runs, the answer is nothing
        rather than the candidates the caller already tried: a document that has
        not moved cannot answer a token it has already refused, and reoffering
        them would spend one more verification per key to reach the same verdict.

        A refetch that cannot reach auth-service raises
        :class:`JWKSUnavailableError`, as :meth:`_fetch` does everywhere else: no
        key was checked, so nothing has been said about the token either way.
        That holds on the failed-verification path too — the answer stays "the
        keys could not be read", which a caller renders as "try again" rather
        than as an invalid-token verdict nothing here established.
        """
        async with self._refetch_lock:
            keys = self._candidate_keys(kid)
            if keys and not _same_keys(keys, rejected):
                return keys
            now = time.monotonic()
            if now < self._refetch_after:
                # Nothing the caller has not already looked at: a non-empty set
                # that differed from ``rejected`` returned above.
                return []
            self._refetch_after = now + _FAILURE_BACKOFF_SECONDS
            await self._fetch()
            return self._candidate_keys(kid)

    async def get_key(
        self, kid: str | None, *, rejected: list[RSAPublicKey] | None = None
    ) -> list[RSAPublicKey]:
        """The keys to verify a token with, refetching once if the cache has nothing better.

        ``kid`` is the header's key id, which auth-service stamps into every token
        it signs, so a token naming a key is answered by that key alone. A token
        that names no key is offered every key the document holds and the
        signature decides between them. A ``kid`` the cached document does not
        hold is a miss, and a miss refetches once — only then, still absent, is
        it a token no known key can have signed.

        ``rejected`` is the candidate set this token has already failed
        verification against, handed back by the caller because nothing in the
        token can say so. A cached document says nothing about whether the keys
        in it are still the current ones, and a token that names no key has no
        other symptom of a rotation than its own failed verification; asking
        again with those candidates asks for the document's answer *now*,
        refetching it if it has not moved since. Without this the rotation is
        answered "invalid token" for the document's whole TTL — the credential
        verdict about a credential that is fine that the refetch above exists to
        prevent.

        Returns the keys worth trying now: the candidates the document holds, or
        an empty list when none of them can still answer — the document holds no
        key the token names, or the candidates have already been rejected and the
        cooldown is holding back the refetch that would replace them. On the
        second look that is also what a signature that is simply wrong gets: one
        refetch, bounded by the same cooldown as a rotation's, so that no key
        verifying a token costs one call to auth-service per cooldown rather than
        one call per unverifiable token. The other edge of that bound, stated
        rather than discovered later: a caller with no credentials at all can keep
        the cooldown armed by sending one unverifiable token per window, and a
        rotation landing inside the window is then not picked up until the
        staleness refresh — which never consults the cooldown — goes out. That is
        the exposure the miss path has always had for a token naming an unknown
        key, it costs the rotation minutes rather than the document's whole
        lifetime, and a second cooldown for this path would buy a shorter window
        at the price of two policies to reason about where one mechanism was the
        point.

        Raises :class:`JWKSUnavailableError` when the question cannot be answered
        at all: auth-service unreachable, or a document that holds no keys.
        """
        await self._refresh_if_stale()

        keys = self._candidate_keys(kid)
        if keys and not _same_keys(keys, rejected or []):
            return keys
        return await self._refetch_once(kid, rejected or [])

    async def aclose(self) -> None:
        await self._client.aclose()


def _claims_if_signed_by(token: str, key: RSAPublicKey, audience: str) -> dict[str, Any] | None:
    """The claims of a token this key verifies, or ``None`` if this key did not sign it.

    ``None`` is left to the caller because it is the one failure that is about the
    *key* rather than the token: another key may verify it, and the caller knows
    which keys have been looked at already. Everything else is the token's own
    problem — expired, an algorithm that is not allowed, unreadable — and is
    answered here, since no key will change it.

    ``audience`` goes to ``decode`` rather than being compared here, because
    passing it is what makes PyJWT read the claim at all: a token minted for
    another audience is refused, and so is one that carries none, since naming an
    audience is also what makes ``aud`` a required claim.
    """
    try:
        return jwt.decode(
            token,
            key,
            algorithms=["RS256"],
            audience=audience,
            options={"verify_exp": True, "require": ["exp"]},
        )
    except InvalidSignatureError:
        return None
    except ExpiredSignatureError as exc:
        raise UnauthorizedException("Token has expired") from exc
    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc


def _claims_signed_by_any(
    token: str, keys: list[RSAPublicKey], audience: str
) -> dict[str, Any] | None:
    """The claims of the first of ``keys`` that signed the token, or ``None`` for none.

    The signer among a keyless token's candidates is the key that verifies the
    signature, since nothing in the token narrows the field. An RS256 signature
    verifies under at most one public key, so the order decides how many
    verifications are spent and never the verdict.
    """
    for key in keys:
        claims = _claims_if_signed_by(token, key, audience)
        if claims is not None:
            return claims
    return None


async def verify_access_token(
    token: str, provider: JWKSProvider, *, audience: str
) -> dict[str, Any]:
    """The claims of a valid access token; raises ``UnauthorizedException`` otherwise.

    ``audience`` is the ``aud`` the token must carry — this service's
    ``jwt_audience``, which is auth-service's ``JWT_AUDIENCE``. It comes from the
    caller rather than from the provider because the provider is a cache of
    *keys*: what a token has to say to be valid is the caller's to state, and the
    middleware already reads the configuration it is stated in.

    ``JWKSUnavailableError`` travels up instead: no key that could still answer
    the token was reachable, so nothing has been said about the token itself. On
    the first attempt that is literal — no key was looked at — and on the second
    it is the answer the refetch could not bring: the cached candidates have all
    been checked and refused, and the keys that could replace them sat behind a
    fetch that did not reach auth-service. A rotation and an outage are the same
    sight from here, and 401 would be a verdict on a credential that may be
    perfectly good; 503 is the answer that asks the caller back instead.

    A signature none of the offered keys matches is the one failure worth a
    second look, and it gets exactly one: the provider refetches the document for
    it (see :meth:`JWKSProvider.get_key`), which is how a rotation reaches a
    token that names no key at all. Expiry and a disallowed algorithm are the
    token's own problems, and no key will change either — nor will one change an
    audience the caller did not ask for, which is the token's own problem too.
    """
    try:
        kid = jwt.get_unverified_header(token).get("kid")
    except InvalidTokenError as exc:
        raise UnauthorizedException("Invalid authentication token") from exc

    # At most two passes: the keys the cached document offers, and — if none of
    # them verifies the token — the keys one refetch brings. The second pass runs
    # only when the first had keys to try and none of them was the signer; the
    # call that fetches them is the last one made here, whose answer is the only
    # thing that could still change the verdict.
    keys = await provider.get_key(kid)
    claims = _claims_signed_by_any(token, keys, audience)
    if claims is None and keys:
        claims = _claims_signed_by_any(token, await provider.get_key(kid, rejected=keys), audience)

    if claims is None:
        raise UnauthorizedException("Invalid authentication token")

    if claims.get("type") == "refresh":
        raise UnauthorizedException("Refresh tokens cannot be used as access tokens")

    if not isinstance(claims.get("sub"), str) or not claims["sub"]:
        raise UnauthorizedException("Token has no subject")

    return claims
