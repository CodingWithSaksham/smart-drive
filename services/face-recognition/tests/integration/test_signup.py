"""The signup endpoint over the real stack: token gate, dlib, PostgreSQL, storage.

The unit suites decide what the flow and the route do with their neighbours
doubled. This module takes the same behaviour through the objects a deployment
uses instead: ``main.app`` with its own middleware and router, a real async
engine against the pgvector database, real JWKS verification over a served
document, and the real dlib engine for every registration whose meaning depends
on the model actually seeing (or not seeing) a face. Only the failures an
install cannot be asked to produce are doubled: an engine that raises, and a
database that is not there.

**The privacy assertion is four claims, and each has its own probe.** "No
signup image bytes reach B2, any database column, any log record, or any
persistent file":

* *object storage* — the client factory is the seam (``aiobotocore``'s
  ``AioSession.create_client``, the one place ``s3.storage`` builds a client),
  so a client that was never created is a client that could not have uploaded
  anything, and the recording double fails the test if one is used at all;
* *the database* — every column of the row a registration writes is serialised
  and searched for the image's bytes in the shapes they take when they land
  somewhere they must not; the **embedding is stored deliberately**, so the
  claim is about the image, not the vector;
* *the logs* — the **serialised** records are searched (the interpolated
  message, the args, the formatted line, the record's own dict), not a message
  string, for the reason this codebase measured: a contract echoing caller JSON
  unbounded, and a key-position echo reaching 151,831 characters, both slipped
  past probes that looked at the wrong shape;
* *the filesystem* — ``builtins.open`` is not enough on its own: a
  ``pathlib.Path.write_bytes`` never reaches it, which an earlier task
  measured. Both are spied on, along with ``cv2.imwrite``, which uses neither.

A control test asserts each search *can* see a leak, so an empty result means
"nothing leaked" rather than "the probe was looking for the wrong string".

**Every row this module writes is deleted by primary key when its test ends**,
on the pass and fail paths alike. That is not tidiness: ``nearest_users``
applies ``LIMIT k`` inside the query, so rows left behind by earlier runs crowd
a later one out of its own query — measured by the task before this one, whose
seventh run matched nobody because five stale vectors filled all five slots.

Deliberately not repeated here, because the unit suites already pin them: the
response body carries no image or embedding (``tests/unit/api/test_main.py``),
the upload is closed on every path, the status-per-failure-type table, and the
token cases that belong to verification itself (expiry, ``alg`` confusion,
key rotation). The tokens here are about this endpoint's behaviour when the
gate refuses one.

The queue the API now sends its scan request on is real here too, in the one
place it is read: the job queue is LocalStack's, the client is the process's own
(``main.SqsScanRequester``), and the queue is named for the test that reads it
rather than shared with the stack — every other test in this module is wired
with a stub, because what they assert is about the registration and not about a
message none of them looks at.
"""

from __future__ import annotations

import base64
import builtins
import logging
import time
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import UUID, uuid4

import aiobotocore.session
import cv2
import httpx2 as httpx
import jwt
import numpy as np
import pytest
from conftest import StubScanRequester, create_queue, drain_queue, upgrade_to_head
from cryptography.hazmat.primitives.asymmetric import rsa
from sqlalchemy import delete, func, select

import main
from auth.jwks import JWKSProvider
from config import config
from database.models import UserFaceEmbedding
from database.session import create_engine, create_session_factory
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceEngine, InferenceError
from schemas.messages import ScanRequestMessage, parse_job_queue_message

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Callable, Iterable, Mapping

    from cryptography.hazmat.primitives.asymmetric.rsa import RSAPrivateKey
    from sqlalchemy.ext.asyncio import AsyncEngine

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]
ARTIFACT = SERVICE_ROOT / "tests" / "data" / "sample_face.jpg"

_PATH = "/faces/register"
_ME_PATH = "/faces/me"
_BYTES_PER_MB = 1024 * 1024

# The four fields a 201 carries (issue #4), kept as a set so a failed
# registration can be asserted to carry none of them.
_SUCCESS_FIELDS = frozenset({"user_id", "model_name", "model_version", "preprocessing_version"})

# A database on the same server that does not exist: the write fails at connect
# time, over the real driver, in milliseconds — a real database failure, not a
# stubbed one. It is a *different* database, so the tables this module reads
# through the verifier are untouched by the attempt.
_MISSING_DATABASE_DSN = (
    "postgresql+psycopg://smartdrive:smartdrive@localhost:5432/smartdrive_absent"
)


# ── Images, vectors, tokens ───────────────────────────────────────────────────


def _rgb(*, red: int = 200, green: int = 20, blue: int = 30, size: int = 16) -> np.ndarray:
    """A solid ``HxWx3`` RGB image whose three channels all differ."""
    image = np.zeros((size, size, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = red, green, blue
    return image


def _png_bytes(image: np.ndarray) -> bytes:
    """``image`` (RGB) as the bytes an upload would carry."""
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _decoded(data: bytes) -> np.ndarray:
    """``data`` decoded to the ``HxWx3`` RGB the engine takes — the flow's own order."""
    bgr = cv2.imdecode(np.frombuffer(data, dtype=np.uint8), cv2.IMREAD_COLOR)
    assert bgr is not None and bgr.size, "the fixture must be a decodable image"
    return cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)


def _vector(*, seed: int) -> np.ndarray:
    """A float32 unit vector shaped like the engine's own output."""
    vector = np.random.RandomState(seed).randn(EMBEDDING_DIM)
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _face(*, seed: int) -> DetectedFace:
    return DetectedFace(embedding=_vector(seed=seed))


def _token(
    private_key: RSAPrivateKey,
    user_id: UUID,
    *,
    type_: str | None = None,
    expires_in: int = 3600,
) -> str:
    """An access token shaped like the ones auth-service issues, signed with pyjwt.

    The user id goes in ``sub`` — the only claim this service reads an identity
    from, and the one a request cannot override. ``aud`` is required beside it:
    ``config.jwt_audience`` is the value this deployment checks, and a token
    carrying anything else — or nothing — is refused before ``sub`` is read.
    """
    now = int(time.time())
    claims: dict[str, Any] = {
        "sub": str(user_id),
        "email": "u@example.com",
        "email_verified": True,
        "iat": now,
        "exp": now + expires_in,
        "jti": "tok-1",
        "aud": [config.jwt_audience],
    }
    if type_ is not None:
        claims["type"] = type_
    return jwt.encode(claims, private_key, algorithm="RS256")


# ── The doubles: an engine that decides, and a client that records ────────────


@dataclass
class StubEngine:
    """The engine boundary, with the test deciding what detection answers.

    A real engine, minus the model: ``detect`` records every image it is handed
    — the record is what "the refusal happened before the engine ran" reads —
    and answers with ``faces`` or raises ``failure``.
    """

    faces: list[DetectedFace] = field(default_factory=list)
    failure: Exception | None = None
    images: list[np.ndarray] = field(default_factory=list)

    def initialize(self) -> None:
        """A no-op: the real engine's model is loaded by its own fixture."""

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        self.images.append(image)
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


class _RecordingS3Client:
    """An S3 client that records every call and writes nothing.

    ``put_object``/``upload_fileobj`` are the calls this probe exists for: any
    of them firing during signup means the photo's bytes could have left the
    process for object storage. Every call is recorded the same way, so the
    assertion is "this path made no object-storage call at all".
    """

    def __init__(self, calls: list[tuple[str, dict[str, Any]]]) -> None:
        self._calls = calls

    async def __aenter__(self) -> _RecordingS3Client:
        return self

    async def __aexit__(self, *exc_info: object) -> bool:
        return False

    def __getattr__(self, name: str) -> Callable[..., Any]:
        async def recorded(*args: Any, **kwargs: Any) -> dict[str, Any]:
            self._calls.append((name, kwargs))
            return {}

        return recorded


# ── Fixtures: the image material ──────────────────────────────────────────────


@pytest.fixture(scope="module")
def portrait() -> bytes:
    """The committed portrait's bytes, exactly as a client would upload them."""
    return ARTIFACT.read_bytes()


@pytest.fixture(scope="module")
def portrait_rgb(portrait: bytes) -> np.ndarray:
    """The portrait decoded to RGB — what the engine is handed, and what it was."""
    return _decoded(portrait)


@pytest.fixture(scope="module")
def portrait_embedding(portrait_rgb: np.ndarray, real_engine: InferenceEngine) -> np.ndarray:
    """The real engine's own vector for the portrait: what a registration stores."""
    faces = real_engine.detect(portrait_rgb)
    assert len(faces) == 1, f"expected one face in {ARTIFACT.name}, found {len(faces)}"
    return faces[0].embedding


@pytest.fixture(scope="module")
def no_face() -> bytes:
    """A decodable image the real detector finds no face in."""
    return _png_bytes(_rgb(red=128, green=128, blue=128, size=64))


@pytest.fixture(scope="module")
def two_faces(portrait_rgb: np.ndarray) -> bytes:
    """The portrait stacked under itself: the real detector finds two faces.

    JPEG rather than the smoke suite's PNG, so the upload stays under a
    megabyte and never reaches Starlette's spool-to-disk threshold — the
    upload of this test is meant to live and die in memory.
    """
    stacked = np.concatenate([portrait_rgb, portrait_rgb], axis=0)
    encoded, buffer = cv2.imencode(
        ".jpg",
        cv2.cvtColor(stacked, cv2.COLOR_RGB2BGR),
        [int(cv2.IMWRITE_JPEG_QUALITY), 95],
    )
    assert encoded, "the composite must encode"
    return buffer.tobytes()


@pytest.fixture(scope="module")
def real_engine() -> InferenceEngine:
    """The real dlib engine, initialized once: loading its weights is the slow part."""
    engine = InferenceEngine()
    engine.initialize()
    return engine


# ── Fixtures: the app, the database and the gate ──────────────────────────────


# What this module's in-process migration did to the process's logging,
# recorded by the ``migrated`` fixture for the test below. Pytest's own logging
# plugin owns the root level while a test runs — it puts it at ``WARNING`` — so
# a test body cannot see what the migration left behind; the fixture, which
# runs the migration, is the only vantage point that can.
_LOGGING_ACROSS_MIGRATION: dict[str, Any] = {}


@pytest.fixture(scope="module", autouse=True)
def migrated() -> None:
    """Bring the schema to head without dropping it.

    Idempotent, like the worker's end-to-end module: this one runs against the
    same database other suites use, so it neither empties it nor depends on
    what they left behind. Running this module alone after the migration suite
    (which empties the schema) still works — ``upgrade head`` builds the schema
    from nothing.

    **This upgrade used to silence the process it ran in, and the fix is in
    ``migrations/env.py``, not here.** ``logging.config.fileConfig``'s
    ``disable_existing_loggers`` default is ``True``, so the in-process upgrade
    measured every service logger ``disabled`` — ``api.signup`` among them —
    and it also moves the root logger to alembic.ini's ``WARN``. Either one
    leaves the signup flow's ``INFO`` line unwritten: the log-privacy probe
    below passed vacuously against a mutation that interpolated the whole
    upload into the success line, with its positive control satisfied by PIL's
    records. ``env.py`` now passes the flag explicitly and restores the level,
    and this fixture records both so the test below can tell; undoing the
    damage here instead would have hidden which of the two files was broken.

    The level is raised to ``INFO`` — what ``install_logging`` sets at import
    in the API and the worker, and therefore what a hosting process has when it
    migrates — because pytest leaves the root at ``WARNING``, which is also
    what alembic.ini asks for: without this the two are indistinguishable, and
    the process's own level is restored before the test body runs.
    """
    root = logging.getLogger()
    level_before = root.level
    root.setLevel(logging.INFO)
    try:
        upgrade_to_head()

        _LOGGING_ACROSS_MIGRATION["level_after"] = root.level
        _LOGGING_ACROSS_MIGRATION["disabled_after"] = sorted(
            name
            for name, logger in logging.root.manager.loggerDict.items()
            if isinstance(logger, logging.Logger) and logger.disabled
        )
    finally:
        root.setLevel(level_before)


def test_the_in_process_migration_leaves_the_processes_logging_on() -> None:
    """The upgrade this module ran must not silence the process it ran in.

    Both halves are asserted, because both were measured to lose records when
    ``migrations/env.py`` called ``fileConfig`` with its defaults: every
    existing logger — ``api.signup`` included — left ``disabled``, and the root
    logger moved from the process's configured level to the ini's ``WARN``.
    The log-privacy probe below is the other, behavioural half of this: it
    requires a record from the flow's own logger, so a regression fails it
    loudly rather than letting it pass over a silenced process.
    """
    assert _LOGGING_ACROSS_MIGRATION["level_after"] == logging.INFO
    assert _LOGGING_ACROSS_MIGRATION["disabled_after"] == []


@pytest.fixture(scope="module")
def signing_key() -> RSAPrivateKey:
    """One key pair for the module: generating one is the slowest thing here."""
    return rsa.generate_private_key(public_exponent=65537, key_size=2048)


def _jwks_document(public_key: Any) -> dict[str, Any]:
    """A JWKS document in the shape auth-service serves (unpadded base64url n/e)."""

    def b64(number: int) -> str:
        raw = number.to_bytes((number.bit_length() + 7) // 8, "big")
        return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()

    numbers = public_key.public_numbers()
    return {
        "keys": [
            {
                "kty": "RSA",
                "use": "sig",
                "alg": "RS256",
                "kid": "test-kid",
                "n": b64(numbers.n),
                "e": b64(numbers.e),
            }
        ]
    }


@pytest.fixture
async def jwks(signing_key: RSAPrivateKey) -> AsyncIterator[JWKSProvider]:
    """The real provider, reading a document served in-process.

    The verification the endpoint meets is therefore the real verification —
    signature, expiry, algorithm — with only the network replaced.
    """
    document = _jwks_document(signing_key.public_key())
    transport = httpx.MockTransport(
        lambda request: httpx.Response(200, json=document, request=request)
    )
    async with httpx.AsyncClient(transport=transport) as http:
        yield JWKSProvider(str(config.jwks_url), client=http)


@pytest.fixture
async def db_engine() -> AsyncIterator[AsyncEngine]:
    """The application's engine, built the way the lifespan builds it."""
    engine = create_engine(str(config.postgres_dsn))
    try:
        yield engine
    finally:
        await engine.dispose()


@pytest.fixture
async def verifier() -> AsyncIterator[AsyncEngine]:
    """A second engine, on its own pool, used to read what was written.

    A different engine means a different pooled connection, which means a
    different PostgreSQL session from the request's: a row this side can see
    the instant the response returns is a row that was *committed*, not one
    still sitting in the request's transaction.
    """
    engine = create_engine(str(config.postgres_dsn))
    try:
        yield engine
    finally:
        await engine.dispose()


@pytest.fixture
def stub_engine() -> StubEngine:
    return StubEngine()


@pytest.fixture
def app(
    db_engine: AsyncEngine,
    jwks: JWKSProvider,
    stub_engine: StubEngine,
    monkeypatch: pytest.MonkeyPatch,
) -> Any:
    """``main.app``, wired the way its lifespan wires it.

    The middleware and the routes are the real ones; the singletons the
    lifespan would build are the ones a request actually needs. The face engine
    is the stub by default; ``real_app`` swaps in the real one. Object storage
    has no entry here because the lifespan builds none — the API never fetches
    an object, and a path that reached for one would be reaching for something
    that does not exist in this process; the B2 probe does not depend on it,
    because the factory it spies on is the one every adapter goes through. The
    queue client is the stub by default for the same kind of reason: it is a
    real entry the lifespan does build, and only the one test that reads a queue
    can use it — the rest would need LocalStack to answer for a message none of
    them looks at.
    """
    for name, value in {
        "config": config,
        "engine": db_engine,
        "session_factory": create_session_factory(db_engine),
        "face_engine": stub_engine,
        "jwks": jwks,
        "scan_requester": StubScanRequester(),
    }.items():
        monkeypatch.setattr(main.app.state, name, value, raising=False)
    return main.app


@pytest.fixture
def real_app(app: Any, real_engine: InferenceEngine, monkeypatch: pytest.MonkeyPatch) -> Any:
    """The same app, with the real dlib engine in place of the stub."""
    monkeypatch.setattr(main.app.state, "face_engine", real_engine)
    return app


@pytest.fixture
def configure(app: Any, monkeypatch: pytest.MonkeyPatch) -> Callable[..., None]:
    """Set the settings a request sees, for one test only."""

    def apply(**overrides: Any) -> None:
        monkeypatch.setattr(main.app.state, "config", config.model_copy(update=overrides))

    return apply


@pytest.fixture
async def broken_database(app: Any, monkeypatch: pytest.MonkeyPatch) -> AsyncIterator[None]:
    """The app's session factory, pointed at a database that is not there.

    The failure a client's write meets is then the real driver's, raised from
    a real connection attempt — not a stub raising ``SQLAlchemyError`` by hand.
    """
    engine = create_engine(_MISSING_DATABASE_DSN)
    monkeypatch.setattr(main.app.state, "session_factory", create_session_factory(engine))
    try:
        yield
    finally:
        await engine.dispose()


@pytest.fixture
async def client(app: Any) -> AsyncIterator[httpx.AsyncClient]:
    """An HTTP client over the real ASGI app (the lifespan is not run)."""
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://test") as http:
        yield http


@pytest.fixture
def token(signing_key: RSAPrivateKey) -> Callable[..., str]:
    """A minter for tokens this deployment would accept."""

    def mint(user_id: UUID, **kwargs: Any) -> str:
        return _token(signing_key, user_id, **kwargs)

    return mint


@pytest.fixture
async def user_ids(verifier: AsyncEngine) -> AsyncIterator[list[UUID]]:
    """The user ids one test registers under, all removed when it ends.

    Deleted by primary key, on the pass and the fail path alike, for the reason
    the module docstring gives: an embedding left behind is a vector that
    crowds a later run's ``LIMIT k`` query. An unpredicated ``DELETE`` is not an
    option — and would be refused by the permission classifier anyway.
    """
    ids: list[UUID] = []
    yield ids
    if ids:
        async with create_session_factory(verifier)() as session:
            await session.execute(
                delete(UserFaceEmbedding).where(UserFaceEmbedding.user_id.in_(ids))
            )
            await session.commit()


def _a_user(user_ids: list[UUID]) -> UUID:
    """A fresh user id, tracked so the test's rows are deleted afterwards."""
    user_id = uuid4()
    user_ids.append(user_id)
    return user_id


# ── The probes' building blocks ───────────────────────────────────────────────


def _rendered(data: bytes) -> list[str]:
    """Every shape an image's bytes take when they land where they must not.

    Four encodings of it — interpolated verbatim, as hex, as a list of
    integers, and as base64, which is what anything carrying bytes somewhere
    they must not would use — and the same four over growing prefixes of it,
    because an echo is usually truncated: a column has a width and a log line
    has a limit, and neither holds a whole photo. The prefixes of the *strings*
    matter as much as the prefixes of the bytes: a renderer cut off at 200
    characters leaves the first 200 characters of a rendering, not the
    rendering of the first 200 bytes. Measured, both ways: a probe with only
    the whole image's renderings watched a 16-byte hex echo of a 70 KB upload
    go by.
    """
    raw = bytes(data)
    shapes: list[str] = []
    for piece in (raw, raw[:64], raw[:32], raw[:16], raw[:8]):
        shapes.extend(
            (
                repr(piece),
                piece.hex(),
                str(list(piece)),
                base64.b64encode(piece).decode(),
            )
        )
    return shapes + [shape[:64] for shape in shapes] + [shape[:32] for shape in shapes]


def _leaks(haystacks: Iterable[str], needle: bytes) -> list[str]:
    """The renderings of ``needle`` that appear in any haystack: empty means none do."""
    return [rendered for rendered in _rendered(needle) if any(rendered in it for it in haystacks)]


def _serialised(records: Iterable[logging.LogRecord]) -> list[str]:
    """Each record in every shape a sink may keep it — the message is only one.

    A record that carried the bytes through its arguments holds them in
    ``args`` until something interpolates them, so searching only
    ``getMessage()`` would miss the leak until a handler formatted it; an
    earlier task measured exactly that class of miss.
    """
    formatter = logging.Formatter("%(name)s %(levelname)s %(message)s")
    shapes: list[str] = []
    for record in records:
        shapes.extend(
            (
                record.getMessage(),
                repr(record.args),
                repr(record.__dict__),
                formatter.format(record),
            )
        )
    return shapes


def _serialise_row(row: Mapping[str, Any]) -> str:
    """The row as text: every column, in one serialisation the search can scan."""
    return repr(dict(row))


@pytest.fixture
def b2_calls(monkeypatch: pytest.MonkeyPatch) -> list[tuple[str, dict[str, Any]]]:
    """Every call the request makes on an object-storage client, recorded.

    The client factory is the seam: every S3 client this service builds comes
    from ``aiobotocore.session.AioSession.create_client``, so a fake there
    sees any code path that reaches for object storage — and a path that never
    creates a client cannot have uploaded anything.
    """
    calls: list[tuple[str, dict[str, Any]]] = []

    @asynccontextmanager
    async def create_client(self: Any, service_name: str, **kwargs: Any) -> AsyncIterator[Any]:
        calls.append((f"create_client:{service_name}", kwargs))
        yield _RecordingS3Client(calls)

    monkeypatch.setattr(aiobotocore.session.AioSession, "create_client", create_client)
    return calls


@pytest.fixture
def disk_writes(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    """Every attempt to put bytes on disk, however the write is made.

    Three routes, because one is not enough: ``builtins.open`` (plain Python
    writes), ``pathlib``'s own writers — a ``Path.write_bytes`` never reaches
    ``builtins.open``, which an earlier task measured — and ``cv2.imwrite``,
    which writes an image through neither. Each is recorded and delegated, so
    the test observes rather than prevents.
    """
    recorded: list[str] = []

    real_open = builtins.open

    def open_spy(file: Any, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if set(mode) & set("wax+"):
            recorded.append(f"open({file!r}, mode={mode!r})")
        return real_open(file, mode, *args, **kwargs)

    real_write_bytes = Path.write_bytes
    real_write_text = Path.write_text
    real_path_open = Path.open

    def write_bytes_spy(self: Path, data: bytes) -> int:
        recorded.append(f"Path.write_bytes({str(self)!r}, {len(data)} bytes)")
        return real_write_bytes(self, data)

    def write_text_spy(self: Path, data: str, **kwargs: Any) -> int:
        recorded.append(f"Path.write_text({str(self)!r}, {len(data)} characters)")
        return real_write_text(self, data, **kwargs)

    def path_open_spy(self: Path, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if set(mode) & set("wax+"):
            recorded.append(f"Path.open({str(self)!r}, mode={mode!r})")
        return real_path_open(self, mode, *args, **kwargs)

    def imwrite_spy(path: Any, *args: Any, **kwargs: Any) -> bool:
        recorded.append(f"cv2.imwrite({path!r})")
        return True

    monkeypatch.setattr(builtins, "open", open_spy)
    monkeypatch.setattr(Path, "write_bytes", write_bytes_spy)
    monkeypatch.setattr(Path, "write_text", write_text_spy)
    monkeypatch.setattr(Path, "open", path_open_spy)
    monkeypatch.setattr(cv2, "imwrite", imwrite_spy)
    return recorded


# ── Reading what a registration wrote ─────────────────────────────────────────


async def _stored_row(verifier: AsyncEngine, user_id: UUID) -> dict[str, Any] | None:
    """Every column of ``user_id``'s row, read on a connection of its own."""
    async with create_session_factory(verifier)() as session:
        row = await session.scalar(
            select(UserFaceEmbedding).where(UserFaceEmbedding.user_id == user_id)
        )
        if row is None:
            return None
        return {column.name: getattr(row, column.name) for column in row.__table__.columns}


async def _row_count(verifier: AsyncEngine, user_id: UUID) -> int:
    async with create_session_factory(verifier)() as session:
        return await session.scalar(
            select(func.count())
            .select_from(UserFaceEmbedding)
            .where(UserFaceEmbedding.user_id == user_id)
        )


async def _post(
    client: httpx.AsyncClient,
    *,
    image: bytes | None = None,
    token: str | None = None,
) -> httpx.Response:
    """One registration request, carrying the parts the caller asked for."""
    files = {"image": ("face.jpg", image, "image/jpeg")} if image is not None else None
    headers = {"Authorization": f"Bearer {token}"} if token is not None else None
    return await client.post(_PATH, files=files, headers=headers)


# ── The registration that works ───────────────────────────────────────────────


async def test_a_valid_registration_answers_201_and_the_row_is_committed_when_it_does(
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    portrait: bytes,
    portrait_embedding: np.ndarray,
) -> None:
    """The whole happy path: real photo, real model, real database, real response.

    The row is read through a second engine the moment the response arrives, so
    the claim is stronger than "a write happened": a transaction still open in
    the request could not be seen from another session, and neither could a
    write scheduled behind the response. What the row holds is the engine's own
    vector for this photo — not merely 128 floats of the right shape.
    """
    user_id = _a_user(user_ids)

    response = await _post(client, image=portrait, token=token(user_id))

    assert response.status_code == 201
    assert response.json() == {
        "user_id": str(user_id),
        "model_name": config.face_model_name,
        "model_version": config.face_model_version,
        "preprocessing_version": config.recorded_preprocessing_version,
    }

    row = await _stored_row(verifier, user_id)
    assert row is not None, "the 201 came back, but no committed row exists for it"
    stored = np.asarray(row["embedding"], dtype=np.float32)
    assert stored.shape == (EMBEDDING_DIM,)
    assert np.array_equal(stored, portrait_embedding), (
        "the stored vector is not the vector this engine produced for this photo"
    )
    assert (row["model_name"], row["model_version"], row["preprocessing_version"]) == (
        config.face_model_name,
        config.face_model_version,
        config.recorded_preprocessing_version,
    )


async def test_a_second_registration_replaces_the_stored_embedding(
    app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """Re-registering is a replacement: one row, ever, holding the newer vector.

    Re-registration is how a user replaces a photo that did not work, so a
    second row would mean a user the index could match twice, and a row still
    holding the first vector would mean a retake that silently did nothing.
    The vectors are the stub's so that "newer" is a value the test knows.
    """
    user_id = _a_user(user_ids)
    first_vector, second_vector = _vector(seed=1), _vector(seed=2)
    assert not np.array_equal(first_vector, second_vector)

    stub_engine.faces = [DetectedFace(embedding=first_vector)]
    first = await _post(client, image=_png_bytes(_rgb()), token=token(user_id))
    assert first.status_code == 201
    before = await _stored_row(verifier, user_id)
    assert before is not None
    assert np.array_equal(np.asarray(before["embedding"], dtype=np.float32), first_vector)

    stub_engine.faces = [DetectedFace(embedding=second_vector)]
    second = await _post(client, image=_png_bytes(_rgb()), token=token(user_id))
    assert second.status_code == 201

    after = await _stored_row(verifier, user_id)
    assert after is not None
    assert await _row_count(verifier, user_id) == 1, "a second registration wrote a second row"
    assert np.array_equal(np.asarray(after["embedding"], dtype=np.float32), second_vector)
    # The same row it always was: replaced in place, not deleted and re-inserted.
    assert after["created_at"] == before["created_at"]
    assert after["updated_at"] >= before["updated_at"]


# ── The lookup: GET /faces/me ─────────────────────────────────────────────────


async def test_me_answers_404_not_registered_before_any_registration(
    app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
) -> None:
    """A signed-in user with no row is told so with a code the client can switch on."""
    user_id = _a_user(user_ids)

    response = await client.get(_ME_PATH, headers={"Authorization": f"Bearer {token(user_id)}"})

    assert response.status_code == 404
    assert response.json()["code"] == "not_registered"
    assert response.json()["detail"]
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)


async def test_me_answers_the_stored_registration_after_one(
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    portrait: bytes,
) -> None:
    """The lookup names the same identity the registration answered with, and no vector."""
    user_id = _a_user(user_ids)
    bearer = token(user_id)
    registered = await _post(client, image=portrait, token=bearer)
    assert registered.status_code == 201

    response = await client.get(_ME_PATH, headers={"Authorization": f"Bearer {bearer}"})

    assert response.status_code == 200
    assert response.json()["user_id"] == str(user_id)
    assert response.json() == registered.json()


async def test_me_refuses_a_request_without_a_token(app: Any, client: httpx.AsyncClient) -> None:
    response = await client.get(_ME_PATH)

    assert response.status_code == 401


# ── The two face policies, with the real detector ─────────────────────────────


def test_the_face_policy_fixtures_hold_what_they_claim(
    real_engine: InferenceEngine,
    portrait_rgb: np.ndarray,
    no_face: bytes,
    two_faces: bytes,
) -> None:
    """Fixture integrity, through the same decode the flow uses.

    A composite that stopped detecting as two faces, or a "no face" image the
    detector found a face in, would make the two policy tests below pass or
    fail for reasons that have nothing to do with registration.
    """
    assert len(real_engine.detect(portrait_rgb)) == 1
    assert len(real_engine.detect(_decoded(no_face))) == 0
    assert len(real_engine.detect(_decoded(two_faces))) == 2


async def test_a_photo_holding_no_face_is_refused_and_nothing_is_stored(
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    no_face: bytes,
) -> None:
    """The detector's empty answer is a rejected registration, not an empty row."""
    user_id = _a_user(user_ids)

    response = await _post(client, image=no_face, token=token(user_id))

    assert response.status_code == 422
    assert response.json()["code"] == "no_face_detected"
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert await _stored_row(verifier, user_id) is None


async def test_a_photo_holding_two_faces_is_refused_and_nothing_is_stored(
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    two_faces: bytes,
) -> None:
    """Two people in the photo: nobody is registered, and no face is picked.

    With two real faces detected, storing either one would be a coin flip on
    who the user is. The refusal is the registration's, not a decode failure:
    the image is a perfectly good photo.
    """
    user_id = _a_user(user_ids)

    response = await _post(client, image=two_faces, token=token(user_id))

    assert response.status_code == 422
    assert response.json()["code"] == "multiple_faces_detected"
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert await _stored_row(verifier, user_id) is None


# ── The gate ──────────────────────────────────────────────────────────────────


async def test_a_request_without_a_token_is_refused_and_nothing_is_stored(
    app: Any,
    client: httpx.AsyncClient,
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """No identity, no registration — and the refusal happens before the image is read."""
    user_id = _a_user(user_ids)

    response = await _post(client, image=_png_bytes(_rgb()))

    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")
    assert set(response.json()) == {"detail"}  # the gate's body, not the route's
    assert stub_engine.images == [], "the gate must refuse before the engine sees an image"
    assert await _stored_row(verifier, user_id) is None


@pytest.mark.parametrize(
    "authorization",
    [
        pytest.param("Bearer not-a-jwt", id="not-a-jwt"),
        pytest.param("Basic dXNlcjpwdw==", id="not-bearer"),
        pytest.param("Bearer", id="no-token"),
    ],
)
async def test_a_malformed_authorization_header_is_refused_and_nothing_is_stored(
    authorization: str,
    client: httpx.AsyncClient,
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    user_id = _a_user(user_ids)

    response = await client.post(
        _PATH,
        files={"image": ("face.jpg", _png_bytes(_rgb()), "image/jpeg")},
        headers={"Authorization": authorization},
    )

    assert response.status_code == 401
    assert stub_engine.images == []
    assert await _stored_row(verifier, user_id) is None


async def test_a_token_signed_by_another_key_is_refused_and_nothing_is_stored(
    client: httpx.AsyncClient,
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """A correctly shaped token the deployment's keys did not sign is not an identity."""
    user_id = _a_user(user_ids)
    foreign_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)

    response = await _post(client, image=_png_bytes(_rgb()), token=_token(foreign_key, user_id))

    assert response.status_code == 401
    assert set(response.json()) == {"detail"}
    assert stub_engine.images == []
    assert await _stored_row(verifier, user_id) is None


async def test_a_refresh_token_is_refused_and_nothing_is_stored(
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """A refresh token is correctly signed and still may not register a face."""
    user_id = _a_user(user_ids)

    response = await _post(client, image=_png_bytes(_rgb()), token=token(user_id, type_="refresh"))

    assert response.status_code == 401
    assert set(response.json()) == {"detail"}
    assert stub_engine.images == []
    assert await _stored_row(verifier, user_id) is None


async def test_a_token_whose_subject_is_not_a_user_id_is_refused(
    client: httpx.AsyncClient,
    user_ids: list[UUID],
    verifier: AsyncEngine,
    signing_key: RSAPrivateKey,
    stub_engine: StubEngine,
) -> None:
    """A real token naming no user this service can write against: refused, not a 500."""
    unusable = jwt.encode(
        {
            "sub": "not-a-user-id",
            "iat": int(time.time()),
            "exp": int(time.time()) + 3600,
        },
        signing_key,
        algorithm="RS256",
    )

    response = await _post(client, image=_png_bytes(_rgb()), token=unusable)

    assert response.status_code == 401
    assert response.headers["www-authenticate"].startswith("Bearer")
    assert set(response.json()) == {"detail"}  # the same shape the gate uses
    assert stub_engine.images == []


# ── Images the flow refuses before the engine ─────────────────────────────────


def _an_unidentified_format(configure: Callable[..., None]) -> bytes:
    """Bytes no header parser identifies, so no size could bound a raster."""
    return b"this is not an image"


def _a_truncated_image(configure: Callable[..., None]) -> bytes:
    """A PNG cut inside its data stream: the size is established, the data is not."""
    data = _png_bytes(_decoded(ARTIFACT.read_bytes()))
    return data[: len(data) // 2]


def _over_the_byte_limit(configure: Callable[..., None]) -> bytes:
    configure(max_image_size_mb=1)
    return b"\x00" * (_BYTES_PER_MB + 1)


def _over_the_pixel_limit(configure: Callable[..., None]) -> bytes:
    """A real image whose declared size is over a test-sized cap."""
    configure(max_image_pixels=100)
    return _png_bytes(_decoded(ARTIFACT.read_bytes()))


@pytest.mark.parametrize(
    ("prepare", "expected_status", "expected_code"),
    [
        pytest.param(_an_unidentified_format, 400, "unknown_image_size", id="unidentified-format"),
        pytest.param(_a_truncated_image, 400, "unreadable_image", id="truncated-image"),
        pytest.param(_over_the_byte_limit, 413, "image_too_large", id="over-byte-limit"),
        pytest.param(_over_the_pixel_limit, 413, "image_too_many_pixels", id="over-pixel-limit"),
    ],
)
async def test_an_upload_the_flow_refuses_answers_its_own_code_before_the_engine_runs(
    prepare: Callable[[Callable[..., None]], bytes],
    expected_status: int,
    expected_code: str,
    client: httpx.AsyncClient,
    configure: Callable[..., None],
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """Each refusal has its own status and code, and none of them reaches a detector.

    The stub engine's record is the ordering: an upload that is too large, too
    many pixels or not an image at all is refused by the flow's own checks, so
    a registration the client can fix never costs a detection pass.
    """
    user_id = _a_user(user_ids)
    image = prepare(configure)

    response = await _post(client, image=image, token=token(user_id))

    assert response.status_code == expected_status
    assert response.json()["code"] == expected_code
    assert response.json()["detail"]
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert stub_engine.images == []
    assert await _stored_row(verifier, user_id) is None


# ── Failures that must never read as success ──────────────────────────────────


async def test_an_inference_failure_is_a_503_and_stores_nothing(
    app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """The engine failing is a server-side condition, not a verdict on the photo."""
    user_id = _a_user(user_ids)
    stub_engine.failure = InferenceError("the model is unavailable")

    response = await _post(client, image=_png_bytes(_rgb()), token=token(user_id))

    assert response.status_code == 503
    assert response.json()["code"] == "inference_failed"
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert len(stub_engine.images) == 1  # the image did reach the engine
    assert await _stored_row(verifier, user_id) is None


async def test_a_database_failure_is_a_500_and_stores_nothing(
    app: Any,
    broken_database: None,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """The real driver's failure, over a real connection attempt, is a reported failure.

    What must not happen is the other outcome: a success reported while nothing
    was stored. The 201 is a promise about a durable row (the flow commits its
    own write), so a write that could not happen has to come back as a failure
    the client can act on — and the table, read through the working database,
    must hold nothing for the user.
    """
    user_id = _a_user(user_ids)
    stub_engine.faces = [_face(seed=1)]

    response = await _post(client, image=_png_bytes(_rgb()), token=token(user_id))

    assert response.status_code == 500
    assert response.json()["code"] == "persistence_failed"
    assert set(response.json()).isdisjoint(_SUCCESS_FIELDS)
    assert await _stored_row(verifier, user_id) is None


async def test_a_failed_registration_leaves_an_existing_embedding_untouched(
    app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    stub_engine: StubEngine,
) -> None:
    """A rejected retake is not a partial write: the old row is exactly as it was.

    The user has a working registration and sends a photo with no face in it.
    The failure has to be total — a row that still holds the new identity but
    the old vector, or a cleared column, would be a half-written registration
    the client was never told about.
    """
    user_id = _a_user(user_ids)
    stub_engine.faces = [_face(seed=1)]
    accepted = await _post(client, image=_png_bytes(_rgb()), token=token(user_id))
    assert accepted.status_code == 201
    before = await _stored_row(verifier, user_id)
    assert before is not None

    stub_engine.faces = []  # the retake holds no face
    rejected = await _post(client, image=_png_bytes(_rgb()), token=token(user_id))

    assert rejected.status_code == 422
    assert rejected.json()["code"] == "no_face_detected"
    after = await _stored_row(verifier, user_id)
    assert after is not None
    assert np.array_equal(after["embedding"], before["embedding"])
    assert (after["model_name"], after["model_version"], after["preprocessing_version"]) == (
        before["model_name"],
        before["model_version"],
        before["preprocessing_version"],
    )
    assert (after["created_at"], after["updated_at"]) == (
        before["created_at"],
        before["updated_at"],
    )


# ── Privacy: no signup image bytes reach B2, a column, a log or a file ────────


async def test_no_signup_image_bytes_reach_object_storage(
    b2_calls: list[tuple[str, dict[str, Any]]],
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    portrait: bytes,
    no_face: bytes,
) -> None:
    """The signup path performs no object-storage call at all, accepted or refused.

    That is what the claim reduces to: B2 is reachable only through a client
    this service builds, and one that was never built cannot have carried
    anything. The refused request is here because keeping a photo the
    registration rejected is the tempting reason to upload it.
    """
    user_id = _a_user(user_ids)

    accepted = await _post(client, image=portrait, token=token(user_id))
    refused = await _post(client, image=no_face, token=token(user_id))

    assert (accepted.status_code, refused.status_code) == (201, 422)
    assert b2_calls == [], f"the signup path used object storage: {b2_calls}"


async def test_no_signup_image_bytes_reach_a_database_column(
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    verifier: AsyncEngine,
    portrait: bytes,
) -> None:
    """Every column of the row a registration writes holds none of the image's bytes.

    The embedding **is** stored, deliberately — the claim is about the image,
    not the vector — so the assertion is that what the row holds is a
    128-dimensional vector and identity text, with no rendering of the photo's
    bytes anywhere in it. The length bound is the second net: a column that
    somehow carried an encoding the search does not know would still be orders
    of magnitude longer than a model name.
    """
    user_id = _a_user(user_ids)

    response = await _post(client, image=portrait, token=token(user_id))

    assert response.status_code == 201
    row = await _stored_row(verifier, user_id)
    assert row is not None
    assert np.asarray(row["embedding"]).shape == (EMBEDDING_DIM,)
    assert _leaks([_serialise_row(row)], portrait) == [], (
        f"a database column carries the image's bytes: {row}"
    )
    for name, value in row.items():
        if isinstance(value, str):
            assert len(value) < 200, f"{name} holds {len(value)} characters"


async def test_no_signup_image_bytes_reach_a_log_record(
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    portrait: bytes,
    no_face: bytes,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """No record of either outcome carries the image, in any of its shapes.

    Both outcomes are covered because they log differently: the success path
    deliberately logs one line, and the refusal path is where an exception's
    text would carry an upload if anything let it.
    """
    user_id = _a_user(user_ids)

    with caplog.at_level(logging.DEBUG):
        accepted = await _post(client, image=portrait, token=token(user_id))
        refused = await _post(client, image=no_face, token=token(user_id))

    assert (accepted.status_code, refused.status_code) == (201, 422)
    # A positive control that names the flow's own logger, not merely "some
    # record": the flow logs one line on success, and a control satisfied by
    # another library's records would let this probe pass over a silenced
    # logger — measured, it did exactly that while `fileConfig` had every
    # service logger disabled (see the ``migrated`` fixture).
    assert any(record.name == "api.signup" for record in caplog.records), (
        f"the flow's own log record was not captured: {[r.name for r in caplog.records]}"
    )
    assert _leaks(_serialised(caplog.records), portrait) == [], (
        "a log record carries the image's bytes"
    )


async def test_no_signup_image_bytes_reach_a_file(
    disk_writes: list[str],
    real_app: Any,
    client: httpx.AsyncClient,
    token: Callable[..., str],
    user_ids: list[UUID],
    portrait: bytes,
    no_face: bytes,
) -> None:
    """No write of any kind happens while an upload is being registered.

    Nothing this service does with a signup photo needs a file, and the upload
    itself is closed by the flow, so a write here would be a copy of the image
    outliving the request. Both outcomes are exercised: a copy kept on the way
    out of a refusal would be the quietest way for the bytes to persist.
    """
    user_id = _a_user(user_ids)

    accepted = await _post(client, image=portrait, token=token(user_id))
    refused = await _post(client, image=no_face, token=token(user_id))

    assert (accepted.status_code, refused.status_code) == (201, 422)
    assert disk_writes == [], f"the signup path wrote to disk: {disk_writes}"


def test_the_privacy_probes_can_see_a_leak(caplog: pytest.LogCaptureFixture) -> None:
    """A positive control for the searches: they find the bytes when they are there.

    The four probes above assert that a search comes back empty, and an empty
    result is also what a search looking for the wrong string returns. This
    feeds the searches deliberate leaks in the shapes a real one arrives in —
    a record that interpolates the whole upload, a record that carries a
    truncated echo of it, and a row holding it — so "nothing found" means
    nothing is there. The truncated echo is the control that matters most: the
    first version of this probe searched only whole-image renderings and was
    measured missing a 16-byte hex echo.
    """
    data = _png_bytes(_rgb())
    control_logger = logging.getLogger("tests.integration.test_signup.control")

    with caplog.at_level(logging.DEBUG, logger=control_logger.name):
        control_logger.info("leaked image: %r", data)
        control_logger.info("leaked image head: %s", data[:16].hex())

    shapes = _serialised(caplog.records)
    assert _leaks(shapes, data) != []

    # The truncated echo specifically — the first 16 bytes as hex, which is the
    # shape a column's width or a log line's limit leaves behind. The probe's
    # first version searched only whole-image renderings and was measured
    # missing exactly this, so it is the one shape the control must pin.
    echo = {"user_id": uuid4(), "model_name": data[:16].hex(), "embedding": [0.5] * EMBEDDING_DIM}
    assert _leaks([_serialise_row(echo)], data) != [], "a truncated hex echo was not found"

    row = {"user_id": uuid4(), "model_name": data.hex(), "embedding": [0.5] * EMBEDDING_DIM}
    assert _leaks([_serialise_row(row)], data) != []


# ── The scan request a registration leaves behind ─────────────────────────────

# LocalStack's endpoint and sentinel credentials, in the shape every integration
# module that owns a queue uses them: reading the developer's real ones would
# make this suite depend on their shell.
_SQS_ENDPOINT = "http://localhost:4566"
_AWS_KWARGS = {
    "region_name": "us-east-1",
    "endpoint_url": _SQS_ENDPOINT,
    "aws_access_key_id": "test",
    "aws_secret_access_key": "test",
}


@pytest.fixture
async def sqs() -> AsyncIterator[Any]:
    """LocalStack's SQS client, made and closed inside the test's own event loop."""
    session = aiobotocore.session.get_session()
    async with session.create_client("sqs", **_AWS_KWARGS) as client:
        yield client


@pytest.fixture
async def scan_queue(sqs: Any) -> AsyncIterator[str]:
    """A job queue this test alone owns, created for it and deleted after it.

    Unique name and a teardown delete for the reason ``test_retroactive.py``'s
    queues fixture gives: LocalStack's volume outlives a run. What matters more
    here is what the name buys — the message this test reads has to be the one
    *this* registration left, and a queue shared with the rest of the stack
    carries other services' messages too.
    """
    url = await create_queue(sqs, f"signup-scan-{uuid4().hex[:12]}")
    try:
        yield url
    finally:
        await sqs.delete_queue(QueueUrl=url)


async def test_a_registration_leaves_one_scan_request_for_its_user_on_the_job_queue(
    real_app: Any,
    client: httpx.AsyncClient,
    sqs: Any,
    scan_queue: str,
    portrait: bytes,
    token: Callable[..., str],
    user_ids: list[UUID],
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The API's half of retroactive matching, read back off a real queue.

    A user who registers after an event sees that event's photographs only
    because the worker is asked to look for them, and this message is the
    asking. The registration goes through the real route, the real flow and the
    real engine, and what it left is read off a real queue — the process's own
    client class, over a queue named for this test.

    The body is parsed by the dispatcher the worker itself enters by
    (``parse_job_queue_message``) rather than read field by field, so a body the
    worker would refuse cannot pass here. The moment is asserted to be unix
    seconds at the moment of registration and not of the scan: the field is a
    second, and a stamp in milliseconds — or at zero — is one no consumer can
    act on.
    """
    user_id = _a_user(user_ids)
    monkeypatch.setattr(
        main.app.state,
        "scan_requester",
        main.SqsScanRequester(client=sqs, queue_url=scan_queue),
    )
    before = int(time.time())

    response = await _post(client, image=portrait, token=token(user_id))

    assert response.status_code == 201
    messages = await drain_queue(sqs, scan_queue)
    assert len(messages) == 1, "one registration asks for exactly one scan"
    message = parse_job_queue_message(messages[0]["Body"])
    assert isinstance(message, ScanRequestMessage)
    assert message.user_id == user_id
    assert before <= message.requested_at <= int(time.time())
