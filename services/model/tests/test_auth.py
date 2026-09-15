"""
Unit tests for gateway JWT authentication (gateway/auth.py, gateway/jwks.py)
and the auth gate in gateway/main.py.

Tokens are built here with `cryptography` directly — never with pyjwt — so a
bug in pyjwt's own signing path cannot mask itself in these assertions.
Fixtures are local: nothing here is shared with other test modules yet.
"""

import base64
import hashlib
import hmac
import json
import logging
import time
from types import SimpleNamespace

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from fastapi import FastAPI
import httpx
import jwt
import pytest

from gateway.auth import AuthClaimsDep
from gateway.jwks import JWKSProvider
import gateway.main as main
from shared.config import cfg
from shared.store import IndexStatusStore

pytestmark = pytest.mark.unit

_JWKS_URL = "https://auth.test/.well-known/jwks.json"
_SUB = "9f8c1e2a-7b3d-4c5e-8f01-2a3b4c5d6e7f"
_EMAIL = "u@example.com"


# ── Token / JWKS helpers ──────────────────────────────────────────────────────


def _b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode()


def _now() -> int:
    return int(time.time())


def sign_token(
    private_key, *, alg: str = "RS256", kid: str | None = None, claims: dict | None = None
) -> str:
    """Hand-rolled JWT signer. `claims` overrides the defaults; a None value drops the claim."""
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


def jwks_for(public_key, kid: str = "test-kid") -> dict:
    """A JWKS document in the shape auth-service serves (unpadded base64url n/e)."""
    numbers = public_key.public_numbers()
    return {
        "keys": [
            {
                "kty": "RSA",
                "use": "sig",
                "kid": kid,
                "alg": "RS256",
                "n": _b64url(numbers.n.to_bytes((numbers.n.bit_length() + 7) // 8, "big")),
                "e": _b64url(numbers.e.to_bytes((numbers.e.bit_length() + 7) // 8, "big")),
            }
        ]
    }


def _bearer(token: str) -> dict[str, str]:
    return {"Authorization": f"Bearer {token}"}


class _JwksServer:
    """MockTransport handler standing in for auth-service; `mode` simulates failures."""

    def __init__(self, jwks: dict) -> None:
        self.jwks = jwks
        self.fetches = 0
        self.mode = "ok"

    def handle(self, request: httpx.Request) -> httpx.Response:
        self.fetches += 1
        if self.mode == "down":
            return httpx.Response(503, request=request)
        if self.mode == "garbage":
            return httpx.Response(200, text="<html>not the JWKS</html>", request=request)
        return httpx.Response(200, json=self.jwks, request=request)


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture(scope="module")
def rsa_keys():
    private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    return private_key, private_key.public_key()


@pytest.fixture
async def client(rsa_keys):
    """
    (app, http client, jwks server) for a minimal protected app.

    ASGITransport deliberately does not run the lifespan — app.state.jwks is
    wired by hand, exactly as main.startup() would.
    """
    _, public_key = rsa_keys
    server = _JwksServer(jwks_for(public_key))
    async with httpx.AsyncClient(transport=httpx.MockTransport(server.handle)) as jwks_http:
        app = FastAPI()
        app.state.jwks = JWKSProvider(_JWKS_URL, ttl=300, client=jwks_http)

        @app.get("/echo")
        async def echo(claims: AuthClaimsDep) -> dict[str, str]:
            return {"sub": claims.sub, "email": claims.email}

        transport = httpx.ASGITransport(app=app)
        async with httpx.AsyncClient(transport=transport, base_url="http://test") as http:
            yield app, http, server


@pytest.fixture
async def real_app(monkeypatch, redis_mock, rsa_keys):
    """The real gateway app with its singletons stubbed in (lifespan never runs)."""
    _, public_key = rsa_keys
    transport = httpx.MockTransport(_JwksServer(jwks_for(public_key)).handle)
    async with httpx.AsyncClient(transport=transport) as jwks_http:
        provider = JWKSProvider(_JWKS_URL, ttl=300, client=jwks_http)
        monkeypatch.setattr(main.app.state, "jwks", provider, raising=False)
        monkeypatch.setattr(main.app.state, "redis", redis_mock, raising=False)
        monkeypatch.setattr(
            main.app.state, "status_store", IndexStatusStore(redis_mock), raising=False
        )
        app_transport = httpx.ASGITransport(app=main.app)
        async with httpx.AsyncClient(transport=app_transport, base_url="http://test") as http:
            yield http


# ── Matrix 1-19: require_auth end-to-end through a real request ───────────────


async def test_1_missing_authorization_header_is_401(client):
    _, http, _ = client
    response = await http.get("/echo")
    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")


async def test_2_non_bearer_scheme_is_401(client):
    _, http, _ = client
    response = await http.get("/echo", headers={"Authorization": "Basic dXNlcjpwdw=="})
    assert response.status_code == 401


async def test_3_bearer_without_token_is_401(client):
    _, http, _ = client
    response = await http.get("/echo", headers={"Authorization": "Bearer"})
    assert response.status_code == 401


async def test_4_garbage_token_is_401(client):
    _, http, _ = client
    response = await http.get("/echo", headers=_bearer("not.a.jwt"))
    assert response.status_code == 401


async def test_5_valid_kidless_token_returns_claims(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    response = await http.get("/echo", headers=_bearer(sign_token(private_key)))
    assert response.status_code == 200
    assert response.json() == {"sub": _SUB, "email": _EMAIL}


async def test_6_expired_token_is_401(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"exp": _now() - 60})
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401


async def test_7_token_without_exp_claim_is_401(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"exp": None})  # None drops the claim
    assert "exp" not in jwt.decode(token, options={"verify_signature": False})
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401


async def test_8_hs256_signed_with_public_key_is_401(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, alg="HS256")
    assert jwt.get_unverified_header(token)["alg"] == "HS256"
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401


async def test_9_alg_none_token_is_401(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, alg="none")
    assert jwt.get_unverified_header(token)["alg"] == "none"
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401


async def test_10_refresh_token_is_401(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"type": "refresh"})
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401


async def test_11_empty_sub_is_401(client, rsa_keys):
    _, http, _ = client
    private_key, _ = rsa_keys
    token = sign_token(private_key, claims={"sub": ""})
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401


async def test_12_token_from_another_keypair_is_401(client, rsa_keys):
    _, http, _ = client
    other_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    response = await http.get("/echo", headers=_bearer(sign_token(other_key)))
    assert response.status_code == 401


async def test_13_unknown_kid_is_401_after_one_refetch(client, rsa_keys):
    """
    The refetch happens (key-rotation guard), then the token is rejected:
    after a fresh fetch the kid is no key of the JWKS, so no key can validate
    the token — an invalid token (401), not a server outage (503).
    """
    _, http, server = client
    private_key, _ = rsa_keys
    await http.get("/echo", headers=_bearer(sign_token(private_key)))
    assert server.fetches == 1

    token = sign_token(private_key, kid="other")
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 401
    assert server.fetches == 2  # exactly one refetch


async def test_14_jwks_unreachable_with_cold_cache_is_503(client, rsa_keys, caplog):
    _, http, server = client
    private_key, _ = rsa_keys
    caplog.set_level(logging.CRITICAL, logger="gateway.jwks")
    server.mode = "down"
    response = await http.get("/echo", headers=_bearer(sign_token(private_key)))
    assert response.status_code == 503


async def test_15_cached_key_survives_auth_service_outage(client, rsa_keys, caplog):
    _, http, server = client
    private_key, _ = rsa_keys
    token = sign_token(private_key)
    assert (await http.get("/echo", headers=_bearer(token))).status_code == 200

    caplog.set_level(logging.CRITICAL, logger="gateway.jwks")
    server.mode = "down"
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 200
    assert server.fetches == 1  # served from the TTL cache


async def test_16_malformed_jwks_body_is_503(client, rsa_keys, caplog):
    _, http, server = client
    private_key, _ = rsa_keys
    caplog.set_level(logging.CRITICAL, logger="gateway.jwks")
    server.mode = "garbage"
    response = await http.get("/echo", headers=_bearer(sign_token(private_key)))
    assert response.status_code == 503


async def test_17_two_requests_fetch_jwks_once(client, rsa_keys):
    _, http, server = client
    private_key, _ = rsa_keys
    token = sign_token(private_key)
    first = await http.get("/echo", headers=_bearer(token))
    second = await http.get("/echo", headers=_bearer(token))
    assert (first.status_code, second.status_code) == (200, 200)
    assert server.fetches == 1


async def test_18_auth_disabled_skips_the_header_check_entirely(client, monkeypatch):
    _, http, server = client
    monkeypatch.setattr("gateway.auth.cfg", SimpleNamespace(auth_enabled=False))

    assert (await http.get("/echo")).status_code == 200  # no Authorization header at all
    bogus = await http.get("/echo", headers={"Authorization": "Basic dXNlcjpwdw=="})
    assert bogus.status_code == 200
    assert bogus.json() == {"sub": "", "email": ""}
    assert server.fetches == 0  # the bypass never touches JWKS


def test_19_provider_rejects_empty_url():
    with pytest.raises(ValueError, match="JWKS_URL"):
        JWKSProvider("", ttl=300)


# ── Matrix 20-22: the boot-time auth config gate ──────────────────────────────


def test_20_enabled_without_jwks_url_refuses_to_boot(monkeypatch):
    monkeypatch.setattr("gateway.main.cfg", SimpleNamespace(auth_enabled=True, jwks_url=""))
    with pytest.raises(RuntimeError, match="JWKS_URL"):
        main._validate_auth_config()


def test_21_disabled_without_jwks_url_boots(monkeypatch):
    monkeypatch.setattr("gateway.main.cfg", SimpleNamespace(auth_enabled=False, jwks_url=""))
    main._validate_auth_config()


def test_22_enabled_with_jwks_url_boots(monkeypatch):
    monkeypatch.setattr("gateway.main.cfg", SimpleNamespace(auth_enabled=True, jwks_url=_JWKS_URL))
    main._validate_auth_config()


# ── Matrix 23-26: the real gateway app is wired up ───────────────────────────


async def test_23_real_app_rejects_missing_token(real_app):
    response = await real_app.get("/events/nope/status")
    assert response.status_code == 401


async def test_24_real_app_accepts_valid_token_then_404s(real_app, rsa_keys):
    private_key, _ = rsa_keys
    response = await real_app.get("/events/nope/status", headers=_bearer(sign_token(private_key)))
    assert response.status_code == 404


async def test_25_real_app_health_needs_no_token(real_app):
    response = await real_app.get("/health")
    assert response.status_code == 200
    assert response.json()["healthy"] is True


async def test_26_protected_routes_reject_anonymous(real_app):
    """Every route the gateway exposes sits behind require_auth.

    Checked by request rather than by sweeping app.routes: FastAPI >= 0.141
    appends an opaque wrapper per include_router instead of flattening the
    child router's routes into app.routes, so there is no flat list of
    APIRoutes to introspect any more. Refusing before the handler runs is the
    property that actually matters — a 401 (not a 422 from body validation)
    also proves the dependency resolves ahead of the request model.
    """
    for method, path in (
        ("POST", "/faces/register"),
        ("DELETE", "/faces/anyone"),
        ("POST", "/events/evt_1/index"),
        ("GET", "/events/evt_1/status"),
    ):
        response = await real_app.request(method, path)
        assert response.status_code == 401, f"{method} {path}"


# ── Matrix 27: the dev bypass boots and shuts down without a JWKS_URL ─────────


class _StubProducer:
    def __init__(self, *_args, **_kwargs) -> None:  # startup passes Kafka tuning kwargs
        return None

    async def start(self) -> None:
        return None

    async def stop(self) -> None:
        return None


class _StubRedis:
    async def close(self) -> None:
        return None


async def test_27_bypass_boot_needs_no_jwks_url(monkeypatch):
    bypass = SimpleNamespace(**{**cfg.model_dump(), "auth_enabled": False, "jwks_url": ""})
    monkeypatch.setattr("gateway.main.cfg", bypass)
    monkeypatch.setattr("gateway.main.AIOKafkaProducer", _StubProducer)
    monkeypatch.setattr("gateway.main.from_url", lambda *_args, **_kwargs: _StubRedis())

    app = FastAPI()
    await main.startup(app)
    assert app.state.jwks is None
    await main.shutdown(app)


# ── Follow-up hardening: refetch throttling and cache preservation ────────────


async def test_28_unknown_kid_refetch_is_throttled(client, rsa_keys):
    """Anonymous junk-kid floods must not amplify onto auth-service."""
    _, http, server = client
    private_key, _ = rsa_keys
    await http.get("/echo", headers=_bearer(sign_token(private_key)))
    assert server.fetches == 1

    first = await http.get("/echo", headers=_bearer(sign_token(private_key, kid="junk-1")))
    assert first.status_code == 401
    assert server.fetches == 2  # one refetch for the first unknown kid

    second = await http.get("/echo", headers=_bearer(sign_token(private_key, kid="junk-2")))
    assert second.status_code == 401
    assert server.fetches == 2  # different kid, same 10s window: no second refetch


async def test_29_failed_refetch_keeps_serving_the_cached_key(
    client, rsa_keys, monkeypatch, caplog
):
    """
    A failed unknown-kid refetch must not invalidate keys that are still fresh.

    Fake clock, ttl=300: cache filled at t=100; junk-kid refetch at t=200 fails
    (transport down) and arms the backoff; at t=350 the cached key is 250s old —
    still fresh — so a valid token is served from it. If the failed refetch had
    zeroed _fetched_at, t=350 would look 350s stale and this would 503.
    """
    _, http, server = client
    private_key, _ = rsa_keys
    clock = [100.0]
    monkeypatch.setattr("gateway.jwks.time.monotonic", lambda: clock[0])
    caplog.set_level(logging.CRITICAL, logger="gateway.jwks")

    token = sign_token(private_key)
    assert (await http.get("/echo", headers=_bearer(token))).status_code == 200
    assert server.fetches == 1

    clock[0] = 200.0
    server.mode = "down"
    junk = await http.get("/echo", headers=_bearer(sign_token(private_key, kid="junk")))
    assert junk.status_code == 503

    fetches_after_refetch = server.fetches
    assert fetches_after_refetch == 2  # the initial fetch + the one failed refetch

    clock[0] = 350.0
    response = await http.get("/echo", headers=_bearer(token))
    assert response.status_code == 200
    assert server.fetches == fetches_after_refetch  # no new fetch: cache still fresh
