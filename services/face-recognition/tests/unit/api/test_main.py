"""Unit tests for the HTTP surface ``main`` serves.

The app under test is ``main.app`` itself, not a copy assembled here: what these
tests exist for is that the wiring ``main`` does — the middleware, the included
router, and the ``app.state`` entries the providers read — is what a request
actually meets. The lifespan is never run (a ``TestClient`` built outside its
context manager does not run it, and running it here would import dlib and open
a database engine), so the fixtures fill ``app.state`` with the doubles a
request needs and nothing else.

The face engine is a stub and the repository write is stubbed out, so what is
under test is the route's own decisions: where the user id comes from, which
failure becomes which status and machine-readable code, what the response may
carry, and what the OpenAPI document promises.
"""

from __future__ import annotations

import io
import json
import logging
import os
import time
import traceback
import uuid
from collections import Counter
from typing import TYPE_CHECKING, Any

import cv2
import jwt
import numpy as np
import pytest
from botocore.exceptions import EndpointConnectionError
from cryptography.hazmat.primitives.asymmetric import rsa
from fastapi import FastAPI
from fastapi.testclient import TestClient
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession, async_sessionmaker
from starlette.datastructures import UploadFile

import main
import observability
from api import signup
from api.exceptions import SignupError
from auth.jwks import JWKSProvider
from config import config
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceError
from schemas.messages import ScanRequestMessage, parse_job_queue_message

if TYPE_CHECKING:
    import httpx2 as httpx
    from cryptography.hazmat.primitives.asymmetric.rsa import RSAPrivateKey, RSAPublicKey

pytestmark = pytest.mark.unit

_PATH = "/faces/register"
_FIELD = "image"
_SUB = "9f8c1e2a-7b3d-4c5e-8f01-2a3b4c5d6e7f"
_OTHER_SUB = "1b2c3d4e-5f60-4718-9a2b-3c4d5e6f7a8b"
_BYTES_PER_MB = 1024 * 1024

# What an exception's own text can carry, and what the formatter must therefore
# never render: a signed URL with a credential in its query.
_SIGNED_URL = "https://s3.us-west-004.backblazeb2.com/photos/p.jpg?X-Amz-Credential=AKIA-s3cr3t"

# The success body, exactly: issue #4 asks for the user id and the identity of
# what was stored. No timestamp (ruling R39), no image, no crop, no vector.
_SUCCESS_FIELDS = frozenset({"user_id", "model_name", "model_version", "preprocessing_version"})

# Every failure the signup flow reports, and the code each must arrive under.
_ERROR_CODES = (
    "image_too_large",
    "image_too_many_pixels",
    "unreadable_image",
    "unknown_image_size",
    "decoder_out_of_memory",
    "no_face_detected",
    "multiple_faces_detected",
    "inference_failed",
    "invalid_embedding",
    "persistence_failed",
    "registration_failed",
)


# ── Images, vectors, tokens ───────────────────────────────────────────────────


def _rgb(*, red: int = 200, green: int = 20, blue: int = 30, size: int = 16) -> np.ndarray:
    """A solid ``HxWx3`` RGB image whose three channels all differ.

    Differing values are the point: equal channels look the same after a BGR
    swap, so the fixture cannot tell a converted image from a raw one.
    """
    image = np.zeros((size, size, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = red, green, blue
    return image


def _png_bytes(image: np.ndarray) -> bytes:
    """``image`` (RGB) as the bytes an upload would carry."""
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _vector(seed: int = 0, dim: int = EMBEDDING_DIM) -> np.ndarray:
    """A float32 unit vector shaped like the engine's own output."""
    vector = np.random.RandomState(seed).randn(dim)
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _face(*, seed: int = 0, dim: int = EMBEDDING_DIM) -> DetectedFace:
    return DetectedFace(embedding=_vector(seed, dim=dim))


def _rendered(value: bytes | np.ndarray) -> list[str]:
    """Every shape ``value`` takes when it lands somewhere it must not.

    Bytes reach a body or a log line as an interpolated ``b'\\x89PNG...'``, as
    hex, or as a list of integers; an embedding reaches one through numpy's own
    rendering, which differs between the float32 the engine holds and the
    float64 the flow checks.
    """
    if isinstance(value, (bytes, bytearray)):
        raw = bytes(value)
        return [repr(raw), raw.hex(), str(list(raw[:32]))]
    vector = np.asarray(value)
    return [
        repr(vector),
        str(vector),
        str(vector.tolist()),
        repr(np.asarray(vector, dtype=np.float32)),
    ]


def _service_handler() -> logging.Handler:
    """The handler this service has installed on the root logger.

    Read off the root logger rather than taken from a name on ``main``, because
    that is where the process actually keeps it, and an empty list still fails
    here rather than at a later line that would have read a stale name. What this
    lookup cannot establish is that *importing* ``main`` is what installed it:
    the handler is a singleton, so a test that ran earlier in the session — the
    lifespan one, which calls the same helper — would satisfy any root-logger
    lookup either way, and this test's subject is uvicorn's adoption rather than
    the installation's timing. That timing is asserted where it can be:
    ``tests/unit/test_observability.py`` asks a fresh interpreter, which has no
    earlier test to inherit a sink from.
    """
    root = logging.getLogger()
    installed = [
        handler
        for handler in root.handlers
        if isinstance(handler.formatter, observability.JsonFormatter)
    ]
    assert installed, "no handler with the service's formatter is installed on the root logger"
    return installed[-1]


@pytest.fixture(scope="module")
def rsa_keys() -> tuple[RSAPrivateKey, RSAPublicKey]:
    """One key pair for the module: generating one is the slowest thing here."""
    private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    return private_key, private_key.public_key()


def _token(
    private_key: RSAPrivateKey,
    *,
    sub: str = _SUB,
    type_: str | None = None,
    expires_in: int = 3600,
) -> str:
    """An access token shaped like the ones auth-service issues.

    Signed with pyjwt rather than by hand, unlike ``tests/unit/auth``, which
    hand-rolls the signature so a pyjwt bug cannot mask itself: verification is
    that module's subject. This one only needs the middleware to let a real,
    correctly signed token through and to turn down the ones it must.
    """
    now = int(time.time())
    claims: dict[str, Any] = {
        "sub": sub,
        "email": "u@example.com",
        "email_verified": True,
        "iat": now,
        "exp": now + expires_in,
        "jti": "tok-1",
    }
    if type_ is not None:
        claims["type"] = type_
    return jwt.encode(claims, private_key, algorithm="RS256")


# ── Doubles ───────────────────────────────────────────────────────────────────


class StubEngine:
    """The engine boundary, with the test deciding what detection answers.

    ``InferenceEngine``'s calls, minus dlib: ``initialize`` records that startup
    reached it, and ``detect`` answers with whatever the test put in ``faces`` or
    raises ``failure``. There is no ``embed`` to double — the engine has no such
    call, and the flow takes the vector ``detect`` already produced.
    """

    def __init__(
        self, faces: list[DetectedFace] | None = None, failure: Exception | None = None
    ) -> None:
        self.faces = faces or []
        self.failure = failure
        self.images: list[np.ndarray] = []
        self.initialized = False
        self.arguments: dict[str, Any] = {}

    def initialize(self) -> None:
        self.initialized = True

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        self.images.append(image)
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


class StubRepository:
    """The write the flow makes, recorded instead of executed.

    It stands in for ``database.repositories.upsert_embedding``: ``failure``
    makes the database-failure path reachable without a database, and
    ``committed`` is what a returned ``RegistrationResult`` is a promise about.
    """

    def __init__(self) -> None:
        self.failure: Exception | None = None
        self.user_ids: list[uuid.UUID] = []
        self.committed = False

    async def __call__(
        self,
        session: AsyncSession,
        user_id: uuid.UUID,
        embedding: Any,
        *,
        model_name: str,
        model_version: str,
        preprocessing_version: str,
    ) -> None:
        self.user_ids.append(user_id)
        if self.failure is not None:
            raise self.failure
        self.committed = True


class StubSessionFactory:
    """The app's session factory, reduced to the one session a request takes.

    ``get_session`` uses the factory as an async context manager; the route
    only passes the session through to the flow, and the flow's write is
    stubbed, so nothing here may reach a database.
    """

    def __init__(self, session: AsyncSession) -> None:
        self.session = session

    def __call__(self) -> StubSessionFactory:
        return self

    async def __aenter__(self) -> AsyncSession:
        return self.session

    async def __aexit__(self, *exc_info: Any) -> bool:
        return False


class StubJwks:
    """The JWKS provider, reduced to the one key the middleware asks it for.

    The middleware reads ``app.state.jwks``; every other verification decision
    — a wrong signature, an expired token, an unknown key, the failure backoff
    — belongs to ``tests/unit/auth``, which drives the real provider.
    """

    def __init__(self, public_key: RSAPublicKey) -> None:
        self.public_key = public_key

    async def get_key(self, kid: str | None) -> list[RSAPublicKey]:
        return [self.public_key]


class StubScanRequester:
    """The app's queue client, reduced to the one call a registration makes.

    The route reaches it through the provider, so this is what makes "the
    registration asked for the token's user, once" checkable without a queue.
    ``failure`` is a queue that will not take the message.
    """

    def __init__(self, failure: Exception | None = None) -> None:
        self.failure = failure
        self.user_ids: list[uuid.UUID] = []

    async def __call__(self, user_id: uuid.UUID) -> None:
        self.user_ids.append(user_id)
        if self.failure is not None:
            raise self.failure


class StubSqsClient:
    """The client the lifespan builds, reduced to being opened, used and closed.

    ``sent`` is every ``send_message`` the process made with it, which is how the
    configured queue is asserted: a client built for the wrong queue, or one the
    lifespan never closes, is invisible from ``app.state`` alone.
    """

    def __init__(self) -> None:
        self.opened = False
        self.closed = False
        self.sent: list[dict[str, Any]] = []

    async def __aenter__(self) -> StubSqsClient:
        self.opened = True
        return self

    async def __aexit__(self, *exc_info: Any) -> bool:
        self.closed = True
        return False

    async def send_message(self, **kwargs: Any) -> dict[str, Any]:
        self.sent.append(kwargs)
        return {"MessageId": "m-1"}


class StubSqsSession:
    """aiobotocore's session, reduced to the one client the lifespan asks it for.

    The real session resolves a credential chain and builds an aiohttp session
    when it is asked for a client, and a unit test may do neither: what is under
    test is which client the lifespan builds and with what. The arguments the
    fake was called with are kept for the same reason the engine's are.
    """

    def __init__(self, client: StubSqsClient) -> None:
        self.client = client
        self.service: str | None = None
        self.arguments: dict[str, Any] = {}

    def create_client(self, service: str, **kwargs: Any) -> StubSqsClient:
        self.service = service
        self.arguments = kwargs
        return self.client


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture
def engine() -> StubEngine:
    return StubEngine()


@pytest.fixture
def repository(monkeypatch: pytest.MonkeyPatch) -> StubRepository:
    """The flow's repository, replaced: nothing here may reach a database."""
    stub = StubRepository()
    monkeypatch.setattr(signup, "upsert_embedding", stub)
    return stub


@pytest.fixture
def scan_requester() -> StubScanRequester:
    return StubScanRequester()


@pytest.fixture
def app(
    engine: StubEngine,
    repository: StubRepository,
    scan_requester: StubScanRequester,
    rsa_keys,
) -> FastAPI:
    """``main.app``, with ``app.state`` filled the way its lifespan fills it.

    The middleware and the routes are the real ones; only the singletons the
    lifespan would build are replaced — the queue client among them, since the
    registration route now reaches one and nothing here may open a connection.
    """
    _, public_key = rsa_keys
    main.app.state.config = config
    main.app.state.face_engine = engine
    main.app.state.session_factory = StubSessionFactory(AsyncSession())
    main.app.state.jwks = StubJwks(public_key)
    main.app.state.scan_requester = scan_requester
    return main.app


@pytest.fixture
def client(app: FastAPI) -> TestClient:
    """A client that does not run the lifespan — see the module docstring."""
    return TestClient(app)


def _post(
    client: TestClient,
    *,
    image: bytes | None = None,
    token: str | None = None,
    form: dict[str, str] | None = None,
    query: dict[str, str] | None = None,
) -> httpx.Response:
    """One registration request, carrying the parts the caller asked for."""
    files = {_FIELD: ("face.png", image, "image/png")} if image is not None else None
    headers = {"Authorization": f"Bearer {token}"} if token is not None else None
    return client.post(_PATH, params=query, files=files, data=form, headers=headers)


# ── The success path ──────────────────────────────────────────────────────────


def test_a_valid_image_and_token_registers_the_face_and_answers_201(
    client: TestClient,
    app: FastAPI,
    engine: StubEngine,
    repository: StubRepository,
    rsa_keys,
) -> None:
    engine.faces = [_face(seed=3)]
    settings = config.model_copy(
        update={"face_model_version": "9.9", "face_preprocessing_version": "2.0"}
    )
    app.state.config = settings

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code == 201
    assert response.json() == {
        "user_id": _SUB,
        "model_name": settings.face_model_name,
        "model_version": "9.9",
        # The base the settings carry with the two encoding knobs composed onto
        # it: the response names the whole pipeline, not only the typed setting.
        "preprocessing_version": "2.0+det=hog+jit=1",
    }
    # The flow commits its own write (ruling R26), so a 201 is a promise about a
    # durable row — one the stub only made durable after the write completed.
    assert repository.committed is True
    assert repository.user_ids == [uuid.UUID(_SUB)]


def test_the_user_id_comes_from_the_token_and_not_from_the_request(
    client: TestClient, engine: StubEngine, rsa_keys
) -> None:
    """This service never creates an Auth user, and no request may name one.

    The id is offered twice on the first request — a form field and a query
    parameter — and neither is consulted: the token's ``sub`` is what is
    registered, and a second token follows its own subject.
    """
    engine.faces = [_face(seed=1)]

    first = _post(
        client,
        image=_png_bytes(_rgb()),
        token=_token(rsa_keys[0], sub=_SUB),
        form={"user_id": _OTHER_SUB},
        query={"user_id": _OTHER_SUB},
    )
    second = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0], sub=_OTHER_SUB))

    assert first.json()["user_id"] == _SUB
    assert second.json()["user_id"] == _OTHER_SUB


def test_the_response_carries_no_image_and_no_embedding(
    client: TestClient, engine: StubEngine, rsa_keys
) -> None:
    """Asserted on the raw body, not the parsed model: nothing may leak at all."""
    image = _png_bytes(_rgb())
    face = _face(seed=7)
    engine.faces = [face]

    response = _post(client, image=image, token=_token(rsa_keys[0]))

    assert response.status_code == 201
    assert set(response.json()) == _SUCCESS_FIELDS
    for needle in (image, face.embedding):
        for rendered in _rendered(needle):
            assert rendered not in response.text, f"the body carries {rendered[:60]!r}"


# ── The retroactive scan a registration asks for ──────────────────────────────


def test_a_registration_asks_the_queue_for_the_tokens_users_scan(
    client: TestClient,
    engine: StubEngine,
    scan_requester: StubScanRequester,
    rsa_keys,
) -> None:
    """A user who registers after an event must still see that event's photographs.

    The message is what asks for that scan, so exactly one goes per registration
    and it names the token's subject: a request for any other user would scan the
    stored faces for somebody who never registered.
    """
    engine.faces = [_face(seed=3)]

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code == 201
    assert scan_requester.user_ids == [uuid.UUID(_SUB)]


def test_a_scan_request_that_could_not_be_sent_is_still_a_201(
    client: TestClient,
    engine: StubEngine,
    repository: StubRepository,
    scan_requester: StubScanRequester,
    rsa_keys,
) -> None:
    """The vector is stored before the queue is asked, so the registration stands.

    Asserted at the route — the status a client sees — and not only in the flow's
    own suite: an exception that reached the handler would be a 500 telling the
    user their registration failed, when what happened is that one scan was lost.
    """
    engine.faces = [_face(seed=3)]
    scan_requester.failure = EndpointConnectionError(endpoint_url="http://localhost:4566")

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code == 201
    assert repository.committed is True  # the row the 201 is a promise about
    assert scan_requester.user_ids == [uuid.UUID(_SUB)]  # and the scan was attempted


# ── Authentication ────────────────────────────────────────────────────────────


def test_a_request_without_a_token_is_401_and_never_reaches_the_route(
    client: TestClient, app: FastAPI, engine: StubEngine
) -> None:
    # The path is served: without this, the 401 below would also hold for a path
    # that does not exist, and the gate would look like the only protection.
    assert _PATH in app.openapi()["paths"]

    response = _post(client, image=_png_bytes(_rgb()))

    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")
    assert set(response.json()) == {"detail"}  # the gate's body, not the route's
    assert engine.images == []  # the gate ran before the route did


def test_a_refresh_token_is_401_and_never_reaches_the_route(
    client: TestClient, engine: StubEngine, rsa_keys
) -> None:
    """A refresh token is correctly signed and still may not register a face."""
    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0], type_="refresh"))

    assert response.status_code == 401
    assert set(response.json()) == {"detail"}
    assert engine.images == []


def test_a_token_whose_subject_is_not_a_user_id_is_refused(
    client: TestClient, engine: StubEngine, rsa_keys
) -> None:
    """A correctly signed token that names no user this service can write against.

    Refused with the gate's own 401 rather than a 500 from an id that will not
    parse, and refused before the route: there is no id to register under.
    """
    response = _post(
        client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0], sub="not-a-user-id")
    )

    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")
    assert set(response.json()) == {"detail"}  # the same shape the gate uses
    assert engine.images == []


def test_the_dev_bypass_leaves_no_identity_and_the_request_is_refused(
    client: TestClient, app: FastAPI, engine: StubEngine
) -> None:
    """``AUTH_ENABLED=false`` skips verification; it does not invent a user.

    The bypass leaves the request without an identity, so the endpoint is
    refused rather than writing an embedding under a fabricated user id — a 401
    with the gate's own shape, not a 500 from a missing one.
    """
    app.state.config = config.model_copy(update={"auth_enabled": False})

    response = _post(client, image=_png_bytes(_rgb()))  # no token, and none needed

    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")
    assert set(response.json()) == {"detail"}  # the same shape the gate uses
    assert engine.images == []


# ── Failures, each mapped by type ─────────────────────────────────────────────


def _over_the_size_limit(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    app.state.config = config.model_copy(update={"max_image_size_mb": 1})
    return b"\x00" * (_BYTES_PER_MB + 1)


def _over_the_pixel_limit(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    app.state.config = config.model_copy(update={"max_image_pixels": 100})
    return _png_bytes(_rgb(size=16))


def _an_unmeasurable_image(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    """Bytes whose size no header parser can establish — refused, not decoded."""
    return b"this is not an image"


def _a_body_the_decoder_cannot_read(
    engine: StubEngine, repository: StubRepository, app: FastAPI
) -> bytes:
    """A PNG truncated inside its data stream: the size is known, the data is not."""
    data = _png_bytes(_rgb())
    return data[: len(data) // 2]


def _out_of_memory_decoder(*args: Any, **kwargs: Any) -> Any:
    """A decoder failing the way cv2 fails when the raster will not fit.

    The status is cv2's own (measured as ``-4`` on a real allocation failure);
    it is set here because a constructed ``cv2.error`` inherits whatever the last
    real one left behind.
    """
    error = cv2.error("Failed to allocate 147000000 bytes")
    error.code = cv2.Error.StsNoMem
    raise error


def _no_face(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    engine.faces = []
    return _png_bytes(_rgb())


def _several_faces(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    engine.faces = [_face(seed=1), _face(seed=2)]
    return _png_bytes(_rgb())


def _a_broken_engine(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    engine.failure = InferenceError("the model is unavailable")
    return _png_bytes(_rgb())


def _a_vector_the_index_cannot_hold(
    engine: StubEngine, repository: StubRepository, app: FastAPI
) -> bytes:
    engine.faces = [_face(seed=1, dim=EMBEDDING_DIM // 2)]
    return _png_bytes(_rgb())


def _a_broken_database(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    engine.faces = [_face(seed=1)]
    repository.failure = SQLAlchemyError("the write failed")
    return _png_bytes(_rgb())


def _an_unmapped_failure(engine: StubEngine, repository: StubRepository, app: FastAPI) -> bytes:
    """A ``SignupError`` whose own type the route has no status for.

    The base class stands in for the failure type a later task adds before the
    route is taught its status: the catch-all is what keeps it an answer with a
    code rather than an unhandled crash.
    """
    engine.failure = SignupError("a failure type the route has not been taught")
    return _png_bytes(_rgb())


@pytest.mark.parametrize(
    ("prepare", "expected_status", "expected_code"),
    [
        pytest.param(_over_the_size_limit, 413, "image_too_large", id="over-size-limit"),
        pytest.param(_over_the_pixel_limit, 413, "image_too_many_pixels", id="over-pixel-limit"),
        pytest.param(_an_unmeasurable_image, 400, "unknown_image_size", id="unmeasurable"),
        pytest.param(_a_body_the_decoder_cannot_read, 400, "unreadable_image", id="unreadable"),
        pytest.param(_no_face, 422, "no_face_detected", id="no-face"),
        pytest.param(_several_faces, 422, "multiple_faces_detected", id="several-faces"),
        pytest.param(_a_broken_engine, 503, "inference_failed", id="inference-failed"),
        pytest.param(_a_vector_the_index_cannot_hold, 500, "invalid_embedding", id="bad-vector"),
        pytest.param(_a_broken_database, 500, "persistence_failed", id="broken-database"),
        pytest.param(_an_unmapped_failure, 500, "registration_failed", id="unmapped-failure"),
    ],
)
def test_each_failure_maps_to_its_own_status_and_code(
    prepare,
    expected_status: int,
    expected_code: str,
    client: TestClient,
    app: FastAPI,
    engine: StubEngine,
    repository: StubRepository,
    rsa_keys,
) -> None:
    """The statuses are the contract; the code is what a client switches on."""
    image = prepare(engine, repository, app)

    response = _post(client, image=image, token=_token(rsa_keys[0]))

    assert response.status_code == expected_status
    assert response.json()["code"] == expected_code
    assert response.json()["detail"]  # a human-readable reason travels with the code
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)


def test_a_decoder_that_cannot_allocate_answers_503(
    monkeypatch: pytest.MonkeyPatch,
    client: TestClient,
    engine: StubEngine,
    repository: StubRepository,
    rsa_keys,
) -> None:
    """The one decode failure that is the server's, not the upload's.

    A raster that did not fit is a condition about this machine — the same
    request may succeed on a retry — so it answers 503 with its own code rather
    than a 400 telling the client its photo is bad.
    """
    monkeypatch.setattr(cv2, "imdecode", _out_of_memory_decoder)

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code == 503
    assert response.json()["code"] == "decoder_out_of_memory"
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert engine.images == []
    assert repository.user_ids == []


def test_a_persistence_failure_reports_an_error_and_never_a_success_body(
    client: TestClient, engine: StubEngine, repository: StubRepository, rsa_keys
) -> None:
    engine.faces = [_face(seed=1)]
    repository.failure = SQLAlchemyError("the write failed")

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code >= 500
    assert response.json()["code"] == "persistence_failed"
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert repository.committed is False


# ── The upload's lifecycle ────────────────────────────────────────────────────


@pytest.fixture
def closes(monkeypatch: pytest.MonkeyPatch) -> list[tuple[UploadFile, str]]:
    """Every ``UploadFile.close`` a request makes, with the file that made it.

    A count alone would not say anything: FastAPI closes the parsed form again
    when the request's exit stack unwinds, so two closes per request are
    expected and neither of them is the route's. What the fixture records is
    therefore the immediate caller of each call, which is what tells the flow's
    own close — the upload's owner — apart from a close this service's route
    added on top, the double close in a spooled file's lifecycle that nothing
    outside the call stack can show.
    """
    calls: list[tuple[UploadFile, str]] = []
    original = UploadFile.close

    async def spy(self: UploadFile) -> None:
        calls.append((self, os.path.basename(traceback.extract_stack()[-2].filename)))
        await original(self)

    monkeypatch.setattr(UploadFile, "close", spy)
    return calls


def _assert_only_the_flow_closed(closes: list[tuple[UploadFile, str]]) -> None:
    """Exactly two closes, and exactly one of them is this service's own.

    Stated as a count per caller rather than as "not from the route", because a
    negative assertion passes for every file it does not name: a second close
    added to the flow, or one added in a new helper, would slip through both the
    exclusion and the count of what *is* named. The one close this service makes
    must be ``api/signup.py``'s — the upload's owner — and the only other closer
    is ``starlette/datastructures.py``, where ``FormData.close`` runs off the
    request's exit stack (FastAPI's `async_exit_stack` middleware).

    The caller name comes from ``traceback.extract_stack()[-2]``, so moving the
    flow's close into a helper makes this fail on the missing ``signup.py``
    instead of quietly weakening — which is the point of naming it positively.
    """
    assert Counter(caller for _, caller in closes) == {"signup.py": 1, "datastructures.py": 1}


def test_the_flow_closes_the_upload_and_the_route_does_not_close_it_again(
    client: TestClient, engine: StubEngine, closes: list[tuple[UploadFile, str]], rsa_keys
) -> None:
    engine.faces = [_face(seed=1)]

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code == 201
    _assert_only_the_flow_closed(closes)
    assert closes[0][0].file.closed is True


def test_the_flow_closes_the_upload_when_the_registration_is_refused(
    client: TestClient, engine: StubEngine, closes: list[tuple[UploadFile, str]], rsa_keys
) -> None:
    engine.faces = []

    response = _post(client, image=_png_bytes(_rgb()), token=_token(rsa_keys[0]))

    assert response.status_code == 422
    _assert_only_the_flow_closed(closes)


# ── Privacy ───────────────────────────────────────────────────────────────────


def test_no_log_record_carries_image_bytes_or_the_embedding(
    client: TestClient,
    engine: StubEngine,
    caplog: pytest.LogCaptureFixture,
    rsa_keys,
) -> None:
    image = _png_bytes(_rgb())
    face = _face(seed=7)
    engine.faces = [face]

    with caplog.at_level(logging.DEBUG):
        response = _post(client, image=image, token=_token(rsa_keys[0]))

    assert response.status_code == 201
    # A positive control: the flow logs one line on success, so the assertions
    # below are not passing over an empty record list.
    assert caplog.records
    messages = [record.getMessage() for record in caplog.records]
    for needle in (image, face.embedding):
        for rendered in _rendered(needle):
            assert all(rendered not in message for message in messages), (
                f"a log record carries data it must not: {rendered[:60]!r}"
            )


# ── The document a client reads ───────────────────────────────────────────────


def test_the_openapi_document_documents_the_whole_contract(client: TestClient, rsa_keys) -> None:
    # The document is behind the same gate as every other path (only the
    # unauthenticated set is exempt, and this path is not in it).
    document = client.get(
        "/openapi.json", headers={"Authorization": f"Bearer {_token(rsa_keys[0])}"}
    ).json()
    operation = document["paths"][_PATH]["post"]
    description = " ".join(operation["description"].split())

    # The upload: the field name, and the formats and limits it accepts.
    body = operation["requestBody"]["content"]["multipart/form-data"]["schema"]
    body_schema = document["components"]["schemas"][body["$ref"].rsplit("/", 1)[-1]]
    assert body_schema["required"] == [_FIELD]
    assert _FIELD in body_schema["properties"]
    assert "JPEG" in description and "PNG" in description
    assert str(config.max_image_size_mb) in description
    assert f"{config.max_image_pixels:,}" in description

    # The auth requirement, and where the user id comes from.
    assert "Bearer" in description
    assert "`sub`" in description

    # The success body: the four fields, and only those.
    created = document["components"]["schemas"]["RegistrationResponse"]
    assert set(created["properties"]) == _SUCCESS_FIELDS
    for field in _SUCCESS_FIELDS:
        assert field in description
    assert "201" in operation["responses"]

    # Every error response, with its own status and every code it may carry.
    for status_code in (400, 401, 413, 422, 500, 503):
        assert str(status_code) in operation["responses"]
        assert operation["responses"][str(status_code)]["description"]
    for code in _ERROR_CODES:
        assert code in description

    # The replacement behaviour issue #4 asks to be documented.
    assert "replaces the stored embedding" in description
    assert "one row per user" in description


def test_the_dead_protected_route_is_gone(app: FastAPI) -> None:
    """The scaffold's placeholder route was reachable with any token; it is not a route now."""
    paths = app.openapi()["paths"]

    assert _PATH in paths
    assert "/protected" not in paths


# ── Wiring ────────────────────────────────────────────────────────────────────


class BrokenEngine(StubEngine):
    """An engine whose model will not load — the case startup must fail on."""

    def initialize(self) -> None:
        raise InferenceError("the dlib face model could not be loaded")


@pytest.fixture
def built_engine(monkeypatch: pytest.MonkeyPatch) -> StubEngine:
    """The lifespan's engine, replaced before it can load any weights.

    Real engines import dlib on ``initialize``, which is exactly what a unit
    test must not do; what is under test is that the lifespan builds one, hands
    it the configured model and starts it, which the recorded arguments show.
    """
    engine = StubEngine()

    def factory(**kwargs: Any) -> StubEngine:
        engine.arguments = kwargs
        return engine

    monkeypatch.setattr(main, "InferenceEngine", factory)
    return engine


@pytest.fixture
def sqs_session(monkeypatch: pytest.MonkeyPatch) -> StubSqsSession:
    """The SQS session the lifespan builds its client from, replaced.

    Same reason as the engine above, one layer down: the real session resolves
    the process's credential chain and opens an aiohttp session when it is asked
    for a client. A unit test has no credentials to resolve and no queue to
    reach, and what it is asserting is what the lifespan *asked* for.
    """
    session = StubSqsSession(StubSqsClient())
    monkeypatch.setattr(main.aiobotocore.session, "get_session", lambda: session)
    return session


async def test_the_lifespan_builds_the_process_singletons(
    built_engine: StubEngine, sqs_session: StubSqsSession
) -> None:
    app = FastAPI()

    async with main.lifespan(app):
        assert app.state.config is config
        assert isinstance(app.state.engine, AsyncEngine)
        assert isinstance(app.state.session_factory, async_sessionmaker)
        assert isinstance(app.state.face_engine, StubEngine)
        assert isinstance(app.state.jwks, JWKSProvider)
        assert isinstance(app.state.scan_requester, main.SqsScanRequester)
        assert built_engine.initialized is True
        assert built_engine.arguments == {
            "detection_model": config.face_detection_model,
            "num_jitters": config.num_jitters,
        }


async def test_the_lifespan_builds_the_queue_client_for_the_configured_queue_and_closes_it(
    built_engine: StubEngine, sqs_session: StubSqsSession
) -> None:
    """Three ways this is wrong and silent, each asserted.

    The client has to be an SQS one against the deployment's region and endpoint
    — a client built for real AWS in a LocalStack deployment fails every send —
    the message has to go to the *job* queue, which is where the worker looks for
    a scan request, and the client has to be closed when serving stops, because
    nothing else closes it. The send is made inside the lifespan, so the queue URL
    is read from the client the process actually used rather than from config.
    """
    app = FastAPI()
    client = sqs_session.client

    async with main.lifespan(app):
        await app.state.scan_requester(uuid.UUID(_SUB))

    assert sqs_session.service == "sqs"
    assert sqs_session.arguments == {
        "region_name": config.sqs_region,
        "endpoint_url": str(config.sqs_endpoint_url),
    }
    assert client.opened is True
    assert [sent["QueueUrl"] for sent in client.sent] == [str(config.sqs_job_queue_url)]
    assert client.closed is True


async def test_the_queue_client_sends_the_contracts_own_body_for_the_user() -> None:
    """What goes on the wire is the worker's body, so it is read the worker's way.

    Parsed through ``parse_job_queue_message`` — the dispatcher the consumer
    itself enters by — rather than by reading fields out of a dictionary, so a
    body the worker would refuse cannot pass here. The moment is asserted to be a
    unix second around now: a stamp of zero, or one in milliseconds, is a field no
    consumer can act on, and the contract only says it is an integer.
    """
    client = StubSqsClient()
    requester = main.SqsScanRequester(client=client, queue_url="http://localhost:4566/job-queue")
    before = int(time.time())

    await requester(uuid.UUID(_SUB))

    after = int(time.time())
    assert [sent["QueueUrl"] for sent in client.sent] == ["http://localhost:4566/job-queue"]
    message = parse_job_queue_message(client.sent[0]["MessageBody"])
    assert isinstance(message, ScanRequestMessage)
    assert message.user_id == uuid.UUID(_SUB)
    assert before <= message.requested_at <= after
    assert message.schema_version == "1.0"


async def test_the_lifespan_hands_the_engine_the_configured_knobs(
    built_engine: StubEngine, sqs_session: StubSqsSession, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The detector and the jitter count reach the engine, and they are not the defaults.

    The two values the engine was handed were asserted, but with the settings
    this suite runs with — ``hog`` and ``1`` — which are the defaults and also
    the literals a hard-coded engine would carry. So the assertion passed whether
    the lifespan read the configuration or not, and the subject of the setting
    next door went untested: ``face_detection_model`` and ``num_jitters`` move
    the encoding, they are recorded in the preprocessing identity, and a process
    that ignored them would claim to be the deployment's pipeline while being
    another one. This runs with values nothing would guess — ``cnn`` and ``3`` —
    which is the same reason the byte cap next door is tested at 3 MiB.
    """
    tuned = config.model_copy(update={"face_detection_model": "cnn", "num_jitters": 3})
    monkeypatch.setattr(main, "config", tuned)
    app = FastAPI()

    async with main.lifespan(app):
        assert built_engine.arguments == {"detection_model": "cnn", "num_jitters": 3}


def test_uvicorn_records_are_written_by_this_services_formatter() -> None:
    """uvicorn's own loggers are adopted, so its tracebacks cannot bypass the formatter.

    uvicorn's log config gives ``uvicorn`` and ``uvicorn.access`` ``propagate:
    False`` and handlers of their own, so a handler installed on the *root*
    logger never sees them — and the record that matters is "Exception in ASGI
    application", which uvicorn writes with ``exc_info`` for every failure this
    service cannot type. That printed the whole traceback in uvicorn's plain-text
    format, unbounded, which is the sink ``observability`` documents as closed:
    an exception is named by its type, because its own text is where a credential
    or a signed URL lives. Both halves are asserted — the wiring, and a real
    record rendered through it — because either alone can be true of a process
    that still prints tracebacks.
    """
    uvicorn_error = logging.getLogger("uvicorn.error")
    handler = _service_handler()

    # Membership rather than equality: a test run has capture handlers of its own
    # attached to loggers that do not propagate, and the assertion that matters is
    # that this service's handler is one of the ones a uvicorn record reaches.
    assert handler in uvicorn_error.handlers
    assert uvicorn_error.propagate is False
    assert handler in logging.getLogger("uvicorn.access").handlers

    stream = io.StringIO()
    previous = handler.setStream(stream)
    try:
        try:
            raise RuntimeError(_SIGNED_URL)
        except RuntimeError:
            uvicorn_error.error("Exception in ASGI application", exc_info=True)
    finally:
        handler.setStream(previous)

    written = stream.getvalue().strip()
    line = json.loads(written)

    assert line["logger"] == "uvicorn.error"
    assert line["message"] == "Exception in ASGI application"
    # Named, never printed: the type is the whole of what the record carries.
    assert line["error"] == "RuntimeError"
    assert _SIGNED_URL not in written


async def test_the_lifespan_fails_startup_when_the_face_model_will_not_load(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Fail fast: a broken model must stop the process, not the first request."""
    monkeypatch.setattr(main, "InferenceEngine", lambda **kwargs: BrokenEngine())

    with pytest.raises(InferenceError):
        async with main.lifespan(FastAPI()):
            pass
