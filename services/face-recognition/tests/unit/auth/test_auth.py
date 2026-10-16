"""Unit tests for JWT verification, written against what auth-service issues.

Access tokens carry ``sub``, ``email``, ``email_verified``, ``exp``, ``iat``,
``jti``, ``iss`` and ``aud``, and their header names the JWKS key that signed
them (``kid``). Tokens here are minted with ``cryptography`` (never with pyjwt's
own signing path, so a bug there cannot mask itself) and the JWKS is served by an
``httpx.MockTransport``, so no test needs the network or a running Auth service.
"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import hmac
import json
import logging
import time

import httpx2 as httpx
import jwt
import pytest
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from fastapi import FastAPI, Request

# Runtime import on purpose: FastAPI resolves route annotations when it builds
# the app, so a type-checking-only import leaves the parameter unresolved (422).
from api.deps import ConfigDep, CurrentUserIdDep  # noqa: TC001
from auth.exceptions import JWKSUnavailableError, UnauthorizedException
from auth.jwks import JWKSProvider, verify_access_token
from auth.middleware import UNAUTHENTICATED_PATHS, AuthMiddleware
from config import config
from observability import format_record

pytestmark = pytest.mark.unit

_JWKS_URL = "https://auth.test/.well-known/jwks.json"
_KID = "test-kid"
_SUB = "9f8c1e2a-7b3d-4c5e-8f01-2a3b4c5d6e7f"
_EMAIL = "u@example.com"

# The audience auth-service stamps — its own `JWT_AUDIENCE` default
# (`services/auth-service/internal/config/config.go`) — written out here rather
# than read from this service's config, because this is the *producer's* half of
# the agreement and the point of the tests below is that the two halves match.
# As a list, because that is the shape it mints: the claim is a `ClaimStrings`,
# which marshals to a JSON array even when it holds one audience.
_AUDIENCE = "smartdrive"


# ── Token / JWKS helpers ──────────────────────────────────────────────────────


def _b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def _now() -> int:
    return int(time.time())


def sign_token(
    private_key, *, alg: str = "RS256", kid: str | None = _KID, claims: dict | None = None
) -> str:
    """Hand-rolled JWT signer. ``claims`` overrides the defaults; a None value drops the claim.

    The header names the key by id — the ``kid`` the JWKS publishes for it —
    because that is what auth-service stamps into every token it signs, so that
    is the path the verifier takes in production. ``kid=None`` mints the keyless
    token the fallback exists for, and only the tests that are about that
    fallback ask for it.
    """
    header = {"alg": alg, "typ": "JWT"}
    if kid is not None:
        header["kid"] = kid
    payload = {
        "sub": _SUB,
        "email": _EMAIL,
        "email_verified": True,
        "iat": _now(),
        "exp": _now() + 3600,
        "jti": "tok-1",
        "aud": [_AUDIENCE],
    }
    for name, value in (claims or {}).items():
        if value is None:
            payload.pop(name, None)
        else:
            payload[name] = value
    header_b64 = _b64url(json.dumps(header).encode())
    payload_b64 = _b64url(json.dumps(payload).encode())
    signing_input = f"{header_b64}.{payload_b64}"
    if alg == "none":
        return signing_input + "."
    if alg == "HS256":
        # The alg-confusion trick: HMAC keyed by the *public* key's SPKI PEM,
        # which an attacker has from the JWKS endpoint.
        secret = private_key.public_key().public_bytes(
            serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo
        )
        signature = hmac.new(secret, signing_input.encode(), hashlib.sha256).digest()
    else:
        signature = private_key.sign(signing_input.encode(), padding.PKCS1v15(), hashes.SHA256())
    return f"{signing_input}.{_b64url(signature)}"


def jwks_for(*public_keys, kid: str = _KID) -> dict:
    """A JWKS document in the shape auth-service serves (unpadded base64url n/e)."""
    keys = []
    for index, public_key in enumerate(public_keys):
        numbers = public_key.public_numbers()
        keys.append(
            {
                "kty": "RSA",
                "use": "sig",
                "alg": "RS256",
                "kid": kid if index == 0 else f"{kid}-{index}",
                "n": _b64url(numbers.n.to_bytes((numbers.n.bit_length() + 7) // 8, "big")),
                "e": _b64url(numbers.e.to_bytes((numbers.e.bit_length() + 7) // 8, "big")),
            }
        )
    return {"keys": keys}


def _bearer(token: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {token}"}


class _JwksServer:
    """MockTransport handler standing in for auth-service; ``mode`` simulates failures.

    ``gate`` holds a fetch open until the test opens it, so a test can put
    requests behind one that is in flight rather than hoping they arrive there.
    """

    def __init__(self, jwks: dict) -> None:
        self.jwks = jwks
        self.fetches = 0
        self.mode = "ok"
        self.gate: asyncio.Event | None = None

    async def handle(self, request: httpx.Request) -> httpx.Response:
        self.fetches += 1
        if self.gate is not None:
            await self.gate.wait()
        if self.mode == "down":
            return httpx.Response(503, request=request)
        return httpx.Response(200, json=self.jwks, request=request)


def _build_app(server: _JwksServer, jwks_http: httpx.AsyncClient) -> FastAPI:
    """A protected app wired the way main.py wires it — through ``app.state``."""
    app = FastAPI()
    app.state.config = config
    app.state.jwks = JWKSProvider(_JWKS_URL, client=jwks_http)
    app.add_middleware(AuthMiddleware)

    @app.get("/me")
    async def me(user_id: CurrentUserIdDep) -> dict[str, str]:
        # The provider hands over a UUID (R42); this probe renders it as a
        # client would see it, which for a canonical id is the claim's own text.
        return {"user_id": str(user_id)}

    @app.get("/healthz")
    async def healthz() -> dict[str, str]:
        return {"status": "ok"}

    # A path that merely *starts with* an unauthenticated one.
    @app.get("/healthz/deep")
    async def healthz_deep(user_id: CurrentUserIdDep) -> dict[str, str]:
        return {"user_id": str(user_id)}

    # What the middleware itself left behind, read without a provider in the
    # way: the only place "the gate was bypassed" is still observable now that
    # a user-scoped dependency refuses an empty id rather than passing it on.
    @app.get("/whoami")
    async def whoami(request: Request) -> dict[str, str]:
        return {"user_id": getattr(request.state, "user_id", "")}

    return app


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture(scope="module")
def rsa_keys():
    private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    return private_key, private_key.public_key()


@pytest.fixture
async def client(rsa_keys):
    """(app, http client, jwks server) for a minimal protected app.

    ASGITransport deliberately does not run the lifespan, so ``app.state`` is
    wired by hand here, exactly as main.py's lifespan would.
    """
    _, public_key = rsa_keys
    server = _JwksServer(jwks_for(public_key))
    async with httpx.AsyncClient(transport=httpx.MockTransport(server.handle)) as jwks_http:
        app = _build_app(server, jwks_http)
        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(transport=transport, base_url="http://test") as http:
            yield app, http, server


# ── A token auth-service would actually issue ─────────────────────────────────


async def test_a_valid_access_token_yields_the_user_id_from_sub(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys

    response = await http.get("/me", headers=_bearer(sign_token(private_key)))

    assert response.status_code == 200
    assert response.json() == {"user_id": _SUB}


async def test_the_user_id_comes_from_sub_not_from_a_user_id_claim(client, rsa_keys):
    """Auth puts the id in ``sub``; a ``user_id`` claim must not shadow it."""
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"user_id": "some-other-id"})

    response = await http.get("/me", headers=_bearer(token))

    assert response.json() == {"user_id": _SUB}


async def test_a_token_without_an_iss_claim_is_accepted(client, rsa_keys):
    """No issuer is pinned here, so a token carrying none is accepted like any other.

    Auth stamps an ``iss`` today; it did not when this test was written, and the
    assertion below is the same either way — nothing in this service reads an
    issuer, because there is no setting to compare the claim against. The token
    here carries none, which is the shape a verifier that pinned one would
    refuse.
    """
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key)
    assert "iss" not in jwt.decode(token, options={"verify_signature": False})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 200


async def test_a_token_carrying_auth_services_audience_is_accepted(client, rsa_keys):
    """The two halves of the ``aud`` agreement, asserted where they meet.

    ``auth-service`` stamps ``aud`` into every token it signs, and PyJWT refuses
    a token that carries one when the verifier names no audience at all — so the
    decoder has to name auth-service's own value, or every real token is a 401.
    The token here is minted with the producer's literal (``_AUDIENCE``) and the
    middleware verifies it against this service's configured value — the real
    pair, on the real path — and the assertion is that the second recognises the
    first.
    """
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key)
    assert jwt.decode(token, options={"verify_signature": False})["aud"] == [_AUDIENCE]

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 200


async def test_a_token_minted_for_another_audience_is_rejected(client, rsa_keys):
    """The claim is *checked*, not merely tolerated: a token for someone else is a 401.

    Naming an audience only makes PyJWT look at the claim — what it does with a
    token that names a different one is refuse it. Without this, a decoder could
    pass the audience check by naming the value it would accept anything for.
    """
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"aud": ["someone-else"]})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


async def test_a_token_without_an_audience_is_rejected(client, rsa_keys):
    """Deliberate, and the price of checking the claim: naming one makes it required.

    PyJWT takes ``audience=`` as "this claim must be present *and* must be this
    value", so a token that carries no ``aud`` at all is refused rather than
    waved through — which is exactly how an access token signed before
    auth-service started stamping one behaves here. The whole transition is
    that: every such access token is rejected, and the last of them is gone once
    auth-service's ``ACCESS_TOKEN_EXPIRY`` (15 minutes by default) has passed
    since the deploy. A refresh token's far longer lifetime bounds nothing on
    this side: this service refuses refresh tokens whatever they carry.
    """
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"aud": None})
    assert "aud" not in jwt.decode(token, options={"verify_signature": False})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


def test_every_token_the_helper_mints_by_default_names_its_key(rsa_keys):
    """The suite mints production's shape, so production's look-up is the one under test.

    auth-service stamps the JWKS's own key id into the header of every token it
    signs (``jwt_service.go``: ``token.Header["kid"] = s.generateKeyID()``, the
    same id the document publishes), so the look-up every authenticated request
    now takes is the one by ``kid``. A suite minting only keyless tokens
    exercises only the every-key fallback, and ``get_key`` could be reduced to
    "the document's only key" — which breaks rotation, the defect this file
    exists to catch — with all of it still green, because nothing here would
    have minted the header that tells the two paths apart. The keyless cases
    below pass ``kid=None`` on purpose, and keep the fallback covered.
    """
    private_key, public_key = rsa_keys

    header = jwt.get_unverified_header(sign_token(private_key))

    assert header["kid"] == jwks_for(public_key)["keys"][0]["kid"]


async def test_a_kid_selects_the_key_it_names_among_the_documents_others(client, rsa_keys):
    """The by-id look-up, where the id is the only thing that can pick the key out.

    The signer is the second key the document lists and the token names it, so an
    answer of "the document's first key" — or "the one cached key" — verifies
    nothing, spends the refetch a failed verification earns, and is refused:
    every rotation would break this way, and no test minting a keyless token
    would see it, since a keyless token names no key to look up.
    """
    _, http, server = client
    _, public_key = rsa_keys
    rotated = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server.jwks = jwks_for(public_key, rotated.public_key())
    token = sign_token(rotated, kid=f"{_KID}-1")

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 200
    assert server.fetches == 1  # the named key, and no second look


async def test_a_keyless_header_resolves_the_single_jwks_key(client, rsa_keys):
    """The fallback, kept covered: a token naming no key is answered by its signature.

    Nothing auth-service signs today looks like this — every token carries the
    ``kid`` of the key that signed it — but the access tokens signed before that
    change do, for the rest of their lifetime, and so does any token that names
    no key. Refusing them would be refusing a credential that is fine.
    """
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, kid=None)
    assert "kid" not in jwt.get_unverified_header(token)

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 200


async def test_a_header_naming_the_jwks_kid_also_resolves(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys

    response = await http.get("/me", headers=_bearer(sign_token(private_key, kid=_KID)))

    assert response.status_code == 200


async def test_a_keyless_token_is_verified_against_every_key_the_document_holds(client, rsa_keys):
    """A keyless token against a document holding two keys is checked, not refused.

    A rotation overlap looks exactly like this: the document holds the key being
    retired and the one replacing it, and a token that names no key — the shape
    every access token had before auth-service stamped a ``kid`` — leaves nothing
    in the token to choose between them. An RS256 signature verifies under at
    most one public key, so trying the candidates cannot accept a forgery — it
    finds the signer, or none of them is it. Refusing instead would take
    authentication down for a document that is merely mid-rotation, and it would
    do so for as long as no token names a key to choose between them with. This
    is the fallback the by-``kid`` look-up above does not reach, and it has to
    stay covered: it is what answers the tokens minted before the deploy.
    """
    _, http, server = client
    _, public_key = rsa_keys
    rotated = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    # The signer is the *second* key in the document, so a verification that
    # stopped at the first candidate could not pass this test.
    server.jwks = jwks_for(public_key, rotated.public_key())
    token = sign_token(rotated, kid=None)
    assert "kid" not in jwt.get_unverified_header(token)

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 200
    assert response.json() == {"user_id": _SUB}
    assert server.fetches == 1  # a second candidate, not a second fetch


async def test_a_keyless_token_no_cached_key_signed_is_rejected(client, rsa_keys):
    """Trying every key is still a verification, so the other direction must hold.

    A document holding two keys is not a document that accepts anything: a token
    signed by neither is refused as a credential — the same 401 one wrong key
    produces — and it earns one refetch first, because a key this process has not
    seen yet is precisely what a token nothing verifies could be carrying.
    """
    _, http, server = client
    _, public_key = rsa_keys
    other = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server.jwks = jwks_for(public_key, other.public_key())
    stranger = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    token = sign_token(stranger, kid=None)
    assert "kid" not in jwt.get_unverified_header(token)

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401
    assert server.fetches == 2  # the fetch, and the one look a failed verification earns


async def test_no_cached_key_signed_the_token_never_yields_claims(rsa_keys, caplog):
    """The rejection direction asserted where a claims dict is what would come back.

    ``verify_access_token`` is the call whose return value the middleware trusts,
    so the failure that matters is not the status code but a *return*: claims for
    a token none of the document's keys signed. It raises instead — for every
    candidate, including the last — and ``pytest.raises`` is the assertion that
    nothing downstream can read claims out of it.
    """
    _, public_key = rsa_keys
    caplog.set_level(logging.CRITICAL, logger="auth.jwks")
    second = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    stranger = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server = _JwksServer(jwks_for(public_key, second.public_key()))
    async with httpx.AsyncClient(transport=httpx.MockTransport(server.handle)) as jwks_http:
        provider = JWKSProvider(_JWKS_URL, client=jwks_http)

        with pytest.raises(UnauthorizedException):
            await verify_access_token(
                sign_token(stranger, kid=None), provider, audience=config.jwt_audience
            )

    assert server.fetches == 2


async def test_a_kid_the_document_lacks_is_refetched_on_a_miss(client, rsa_keys):
    """A key this process has not seen refetches the document instead of rejecting the token.

    The cached document is fresh by TTL, so nothing else would make this process
    look again: every request naming a key it does not hold would be answered
    "invalid token" — a credential verdict on a credential that is fine — for the
    rest of the TTL, which is five minutes by default.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    # Warm the cache with the key that is current, so the rotation below is a
    # miss against a document that is still fresh.
    warmed = await http.get("/me", headers=_bearer(sign_token(private_key)))
    assert warmed.status_code == 200
    assert server.fetches == 1

    rotated = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server.jwks = jwks_for(rotated.public_key(), kid="rotated")

    response = await http.get("/me", headers=_bearer(sign_token(rotated, kid="rotated")))

    assert response.status_code == 200
    assert server.fetches == 2

    # And the key is now the cached one, so the next token signed with it is
    # served without another fetch: the refetch is per rotation, not per token.
    again = await http.get("/me", headers=_bearer(sign_token(rotated, kid="rotated")))
    assert again.status_code == 200
    assert server.fetches == 2


async def test_a_rotation_reaches_a_token_that_carries_no_kid(client, rsa_keys):
    """Where no header names the key, a rotation is visible only as a failed verification.

    This is the fallback's rotation: the token names nothing, so there is no
    header for the rotation to show up in, the cached document's single key is
    the only candidate, and the rotation is exactly the fact that the
    verification against it fails. With no second look behind that failure,
    every token signed with the new key is answered "invalid token" until the
    TTL runs out: five minutes of telling clients their good credentials are
    bad. A ``kid``-bearing token names the key instead and misses the document
    rather than failing against it — the same refetch by the other door.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    assert (await http.get("/me", headers=_bearer(sign_token(private_key)))).status_code == 200
    assert server.fetches == 1

    rotated = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server.jwks = jwks_for(rotated.public_key(), kid="rotated")
    token = sign_token(rotated, kid=None)
    assert "kid" not in jwt.get_unverified_header(token)

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 200
    assert server.fetches == 2

    # The document the refetch brought is the one now cached, so the next token
    # signed with the rotated key is served without another fetch: the refetch is
    # per rotation, not per token.
    assert (
        await http.get("/me", headers=_bearer(sign_token(rotated, kid=None)))
    ).status_code == 200
    assert server.fetches == 2


async def test_a_rotation_is_one_refetch_for_every_token_waiting_on_it(client, rsa_keys):
    """Requests arriving while the rotation is being fetched are served, not refused.

    The refetch is a network round trip, and answering from the document it is
    about to replace is what the miss path exists to stop: during a rotation,
    every token signed with the arriving key would be told it is invalid. The
    gate below holds the fetch open, so the window is a fact of this test rather
    than a race it hopes to win.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    assert (await http.get("/me", headers=_bearer(sign_token(private_key)))).status_code == 200

    rotated = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server.jwks = jwks_for(rotated.public_key(), kid="rotated")
    server.gate = asyncio.Event()
    tokens = [_bearer(sign_token(rotated, kid="rotated")) for _ in range(3)]

    pending = [asyncio.create_task(http.get("/me", headers=token)) for token in tokens]
    while server.fetches < 2:  # the warm fetch was the first; this is the refetch
        # A bare yield, not a wait: create_task only schedules, and the requests
        # above advance one step per turn this task gives up.
        await asyncio.sleep(0)
    for _ in range(50):  # let the other two reach the miss and wait behind it
        # Turns spent on purpose, with no condition left to poll: both have to
        # get as far as the fetch in flight before the gate opens.
        await asyncio.sleep(0)
    server.gate.set()

    responses = await asyncio.gather(*pending)

    assert [response.status_code for response in responses] == [200, 200, 200]
    assert server.fetches == 2, "one refetch for the burst, not one per token"


async def test_a_kidless_rotation_is_one_refetch_for_every_token_waiting_on_it(client, rsa_keys):
    """The wait-for-the-fetch property has to hold where nothing names the key.

    Every request inside the round trip is refused by the key the fetch is
    replacing, so unlike the kid-bearing case each of them fails its *first*
    verification and comes back for the second — the same refetch, not one each.
    They wait behind the one in flight and are verified against the key it
    brought, and the burst still costs auth-service a single call.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    assert (await http.get("/me", headers=_bearer(sign_token(private_key)))).status_code == 200

    rotated = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    server.jwks = jwks_for(rotated.public_key(), kid="rotated")
    server.gate = asyncio.Event()
    tokens = [sign_token(rotated, kid=None) for _ in range(3)]
    assert all("kid" not in jwt.get_unverified_header(token) for token in tokens)

    pending = [asyncio.create_task(http.get("/me", headers=_bearer(token))) for token in tokens]
    # Bounded, unlike the kid-bearing twin above: a service that never refetches
    # at all is one of the outcomes this test exists to catch, and waiting for a
    # fetch that will not come is a hang rather than a failure.
    for _ in range(200):
        if server.fetches >= 2:  # the warm fetch was the first; this is the refetch
            break
        # A bare yield, not a wait: create_task only schedules, and the requests
        # above advance one step per turn this task gives up.
        await asyncio.sleep(0)
    for _ in range(50):  # let the other two fail and wait behind it
        # Turns spent on purpose, with no condition left to poll: both have to
        # reach the refetch in flight before the gate opens.
        await asyncio.sleep(0)
    server.gate.set()

    responses = await asyncio.gather(*pending)

    assert [response.status_code for response in responses] == [200, 200, 200]
    assert server.fetches == 2, "one refetch for the burst, not one per token"


async def test_a_key_that_stays_unknown_is_not_refetched_per_request(client, rsa_keys):
    """One refetch per rotation, not one per token: the cooldown is armed before the fetch.

    A flood of tokens naming a key this JWKS does not have must not become a
    flood of calls to auth-service — the reason the failure backoff exists at all
    — while the verdict stays a credential one: the token names a key a freshly
    fetched document does not hold.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    assert (await http.get("/me", headers=_bearer(sign_token(private_key)))).status_code == 200

    for _ in range(3):
        response = await http.get(
            "/me", headers=_bearer(sign_token(private_key, kid="rotated-away"))
        )
        assert response.status_code == 401

    assert server.fetches == 2  # the warm fetch, and one refetch for the miss


async def test_a_bad_signature_is_not_refetched_per_request(client, rsa_keys):
    """A forged signature on a well-formed token costs one refetch, not one per token.

    Nothing can tell "signed with a key that has not arrived yet" from "signed by
    someone holding no key of auth-service's" before looking, so the look is
    spent on both. What it must not become is a call to auth-service per bad
    token — that is the flood the provider's cooldown exists for — and the
    verdict stays a credential one either way.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    assert (await http.get("/me", headers=_bearer(sign_token(private_key)))).status_code == 200

    forged = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    for _ in range(3):
        response = await http.get("/me", headers=_bearer(sign_token(forged)))
        assert response.status_code == 401

    assert server.fetches == 2  # the warm fetch, and one look behind the failure


async def test_an_unknown_kid_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys

    response = await http.get("/me", headers=_bearer(sign_token(private_key, kid="rotated-away")))

    assert response.status_code == 401


# ── Tokens that must be rejected ──────────────────────────────────────────────


async def test_an_expired_token_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"exp": _now() - 60})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


async def test_a_token_without_exp_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"exp": None})  # None drops the claim
    assert "exp" not in jwt.decode(token, options={"verify_signature": False})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


async def test_a_refresh_token_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"type": "refresh"})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


async def test_a_token_signed_with_another_key_is_rejected(client, rsa_keys):
    _, http, _ = client
    other_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)

    response = await http.get("/me", headers=_bearer(sign_token(other_key)))

    assert response.status_code == 401


async def test_an_alg_none_token_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, alg="none")
    assert jwt.get_unverified_header(token)["alg"] == "none"

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


async def test_an_hs256_token_signed_with_the_public_key_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, alg="HS256")
    assert jwt.get_unverified_header(token)["alg"] == "HS256"

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


async def test_an_empty_subject_is_rejected(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"sub": ""})

    response = await http.get("/me", headers=_bearer(token))

    assert response.status_code == 401


# ── The Authorization header ──────────────────────────────────────────────────


async def test_a_missing_authorization_header_is_rejected(client):
    _, http, _ = client

    response = await http.get("/me")

    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")


@pytest.mark.parametrize(
    "authorization",
    [
        "Basic dXNlcjpwdw==",  # not a Bearer token
        "Bearer",  # no token
        "Bearer ",  # empty token
        "bearerx",  # scheme-like prefix, no separator
        "not.a.jwt",  # scheme that is not a scheme at all
        "Bearer not-a-jwt",  # right scheme, unusable token
    ],
)
async def test_a_malformed_authorization_header_is_rejected(client, authorization):
    _, http, _ = client

    response = await http.get("/me", headers={"Authorization": authorization})

    assert response.status_code == 401


# ── The JWKS client ───────────────────────────────────────────────────────────


async def test_the_jwks_is_fetched_once_and_then_cached(client, rsa_keys):
    _, http, server = client
    private_key, _ = rsa_keys
    token = sign_token(private_key)

    first = await http.get("/me", headers=_bearer(token))
    second = await http.get("/me", headers=_bearer(token))

    assert (first.status_code, second.status_code) == (200, 200)
    assert server.fetches == 1


async def test_an_unreachable_jwks_is_503_and_not_401(client, rsa_keys, caplog):
    _, http, server = client
    caplog.set_level(logging.CRITICAL, logger="auth.jwks")
    server.mode = "down"

    response = await http.get("/me", headers=_bearer(sign_token(rsa_keys[0])))

    assert response.status_code == 503


async def test_a_failed_fetch_renders_the_type_and_never_the_url_or_the_exception(caplog):
    """The line a failed fetch writes is the one place ``JWKS_URL`` could reach a log.

    ``JWKS_URL`` is deployment configuration, and a URL can carry a credential in
    its userinfo and a token in its query — the shape this asserts against — while
    an exception's own text is where a host name or a credential lives as well.
    So the record names the failure by its type and renders neither. Nothing a
    caller needs goes with them: the ``JWKSUnavailableError`` raised beside this
    line says what could not be read, in text this service wrote.
    """
    credential = "svc-user:s3cr3t-PASSWORD"
    token = "TOKEN-abc123"  # noqa: S105 — a literal to look for, not a credential
    url = f"https://{credential}@jwks.invalid/keys?access_token={token}"

    async def unreachable(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("[Errno -2] Name or service not known", request=request)

    async with httpx.AsyncClient(transport=httpx.MockTransport(unreachable)) as jwks_http:
        provider = JWKSProvider(url, client=jwks_http)
        with (
            caplog.at_level(logging.ERROR, logger="auth.jwks"),
            pytest.raises(JWKSUnavailableError),
        ):
            await provider.get_key(None)

    assert caplog.records, "the failed fetch wrote no record at all"
    line = format_record(caplog.records[-1])
    assert credential not in line
    assert token not in line
    assert "ConnectError" in line  # the type is what the record keeps


async def test_a_jwks_without_keys_is_503(client, rsa_keys, caplog):
    _, http, server = client
    caplog.set_level(logging.CRITICAL, logger="auth.jwks")
    server.jwks = {"keys": []}

    response = await http.get("/me", headers=_bearer(sign_token(rsa_keys[0])))

    assert response.status_code == 503


async def test_an_expired_cache_refetches_the_keys(rsa_keys, caplog):
    _, public_key = rsa_keys
    caplog.set_level(logging.CRITICAL, logger="auth.jwks")
    server = _JwksServer(jwks_for(public_key))
    async with httpx.AsyncClient(transport=httpx.MockTransport(server.handle)) as jwks_http:
        provider = JWKSProvider(_JWKS_URL, ttl=0, client=jwks_http)

        assert await provider.get_key(None)
        assert await provider.get_key(None)

    assert server.fetches == 2  # a TTL, not a key pinned for the process's lifetime


async def test_a_failed_fetch_is_not_retried_immediately(rsa_keys, caplog):
    """A token flood during an outage must not become a flood against auth-service."""
    _, public_key = rsa_keys
    caplog.set_level(logging.CRITICAL, logger="auth.jwks")
    server = _JwksServer(jwks_for(public_key))
    server.mode = "down"
    async with httpx.AsyncClient(transport=httpx.MockTransport(server.handle)) as jwks_http:
        provider = JWKSProvider(_JWKS_URL, ttl=300, client=jwks_http)

        for _ in range(3):
            with pytest.raises(JWKSUnavailableError):
                await provider.get_key(None)

    assert server.fetches == 1  # the rest were answered from the backoff


async def test_a_cache_expiring_under_a_burst_is_refetched_once(rsa_keys, caplog):
    """The TTL boundary is a stampede of its own: requests that find the cache old are one GET.

    The stamp that says how old the document is moves only when a fetch succeeds,
    so every request evaluating the staleness check while the first refetch is in
    flight reads the same stale cache. Without a lock around that path each of
    them starts a GET of its own — the amplification the cooldown stops on the
    miss path, unstopped here — and an auth-service that is slow holds all of them
    to the client timeout.

    The stamp is aged by hand rather than by sleeping, so the burst arrives at
    the boundary by construction instead of by timing.
    """
    _, public_key = rsa_keys
    caplog.set_level(logging.CRITICAL, logger="auth.jwks")
    server = _JwksServer(jwks_for(public_key))
    async with httpx.AsyncClient(transport=httpx.MockTransport(server.handle)) as jwks_http:
        provider = JWKSProvider(_JWKS_URL, client=jwks_http)
        assert await provider.get_key(None)  # the warm fetch
        # Aged past the TTL by hand, against the same clock the provider reads:
        # 0.0 is only "long ago" on a machine that has been up for a TTL, and a
        # CI runner's monotonic clock starts at its own boot.
        provider._fetched_at = time.monotonic() - provider._ttl - 1.0

        server.gate = asyncio.Event()
        pending = [asyncio.create_task(provider.get_key(None)) for _ in range(5)]
        for _ in range(200):
            if server.fetches >= 2:  # the warm fetch was the first; this is the refetch
                break
            # A bare yield, not a wait: create_task only schedules, and the
            # requests above advance one step per turn this task gives up.
            await asyncio.sleep(0)
        for _ in range(50):  # let the other four reach the staleness check
            # Turns spent on purpose, with no condition left to poll: all four
            # have to be past the check before the gate opens.
            await asyncio.sleep(0)
        server.gate.set()
        keys = await asyncio.gather(*pending)

    assert all(keys)  # every request was handed the document's keys, not an empty answer
    assert server.fetches == 2  # the warm fetch, and one for the whole burst


async def test_the_provider_is_substitutable_without_touching_module_state(rsa_keys):
    """The middleware asks ``app.state.jwks`` for keys — no module-level client to patch."""
    _, public_key = rsa_keys

    class _StubProvider:
        async def get_key(self, kid: str | None):
            assert kid == _KID  # the header's kid is what the middleware hands over
            return [public_key]

    app = FastAPI()
    app.state.config = config
    app.state.jwks = _StubProvider()

    @app.get("/me")
    async def me(user_id: CurrentUserIdDep) -> dict[str, str]:
        return {"user_id": str(user_id)}

    app.add_middleware(AuthMiddleware)
    transport = httpx.ASGITransport(app=app)
    private_key, _ = rsa_keys
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as http:
        response = await http.get("/me", headers=_bearer(sign_token(private_key)))

    assert response.status_code == 200
    assert response.json() == {"user_id": _SUB}


# ── The bypass ────────────────────────────────────────────────────────────────


async def test_auth_disabled_bypasses_verification_and_yields_no_identity(client):
    """The bypass skips the token check; it does not invent a user to serve.

    Nothing is verified, so no header is needed and the JWKS is never fetched —
    the middleware's own record says so. What it leaves on the request is no
    identity at all, so a route that needs one is refused rather than served
    under a fabricated id (R42).
    """
    app, http, server = client
    app.state.config = config.model_copy(update={"auth_enabled": False})

    passed_the_gate = await http.get("/whoami")  # no Authorization header at all
    needs_an_identity = await http.get("/me")

    assert passed_the_gate.status_code == 200
    assert passed_the_gate.json() == {"user_id": ""}
    assert needs_an_identity.status_code == 401
    assert server.fetches == 0  # the bypass never reaches the JWKS


async def test_only_the_listed_paths_are_unauthenticated(client):
    _, http, _ = client

    assert "/healthz" in UNAUTHENTICATED_PATHS
    assert (await http.get("/healthz")).status_code == 200
    assert (await http.get("/healthz/deep")).status_code == 401


async def test_a_request_cannot_talk_its_way_past_verification(client):
    """The switch is configuration; nothing a client sends can reach it."""
    _, http, _ = client

    response = await http.get(
        "/me?auth_enabled=false",
        headers={"X-Auth-Enabled": "false", "Authorization": "Basic dXNlcjpwdw=="},
    )

    assert response.status_code == 401


async def test_the_config_provider_comes_from_the_app_it_serves():
    app = FastAPI()
    app.state.config = config

    @app.get("/settings")
    async def settings(settings: ConfigDep) -> dict[str, bool]:
        return {"auth_enabled": settings.auth_enabled}

    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as http:
        response = await http.get("/settings")

    assert response.json() == {"auth_enabled": True}


async def test_the_user_id_dependency_fails_closed_without_the_middleware():
    """A route reached without the gate cannot pick up an identity from nowhere."""
    app = FastAPI()

    @app.get("/me")
    async def me(user_id: CurrentUserIdDep) -> dict[str, str]:
        return {"user_id": str(user_id)}

    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as http:
        response = await http.get("/me")

    assert response.status_code == 401
