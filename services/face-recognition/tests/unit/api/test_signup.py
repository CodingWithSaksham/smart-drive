"""Unit tests for the signup flow in ``signup``.

The engine and the repository are both stubbed, so nothing here loads dlib's
weights or reaches PostgreSQL: those boundaries have their own tests. What is
under test is the flow's own decisions — the order of its checks, which
registrations it refuses, what it writes, and what it must never let out.

The privacy assertions are why several of these tests exist. An image, a crop or
a vector must not reach a log line, the database, object storage or a response,
and this flow is the last place that can guarantee it.
"""

from __future__ import annotations

import asyncio
import builtins
import io
import logging
import threading
import time
import uuid
from collections.abc import Callable
from dataclasses import dataclass, field
from typing import Any, cast
from unittest.mock import AsyncMock

import cv2
import numpy as np
import pytest
from botocore.exceptions import EndpointConnectionError
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.ext.asyncio import AsyncSession
from starlette.datastructures import UploadFile

from api import signup
from api.exceptions import (
    DecoderOutOfMemoryError,
    ImageTooLargeError,
    ImageTooManyPixelsError,
    InferenceFailedError,
    InvalidEmbeddingError,
    MultipleFacesDetectedError,
    NoFaceDetectedError,
    PersistenceFailedError,
    SignupError,
    UnknownImageSizeError,
    UnreadableImageError,
)
from config import Config, config
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceEngine, InferenceError

pytestmark = pytest.mark.unit

_USER_ID = uuid.UUID("8d3f0d0e-4f6e-4a1e-9d3e-2a52f1c9d4b7")
_BYTES_PER_MB = 1024 * 1024


# ── Fixtures and doubles ──────────────────────────────────────────────────────


def _rgb(*, red: int = 200, green: int = 20, blue: int = 30, size: int = 16) -> np.ndarray:
    """A solid ``HxWx3`` RGB image whose three channels all differ.

    Differing values are the point: an image with equal channels looks the same
    after a BGR swap, and the RGB test would then pass whatever the flow did.
    """
    image = np.zeros((size, size, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = red, green, blue
    return image


def _png_bytes(image: np.ndarray) -> bytes:
    """``image`` (RGB) as the bytes an upload would carry.

    ``imencode`` writes BGR like every other cv2 encoder, so converting first is
    what makes the decode-and-convert round trip return exactly ``image``. PNG
    because it is lossless: the channel assertions below compare exact values.
    """
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _upload(data: bytes, *, filename: str = "face.png") -> UploadFile:
    """An upload over ``data``, shaped like the one a multipart route hands over."""
    return UploadFile(io.BytesIO(data), filename=filename, size=len(data))


def _half_png() -> bytes:
    """A PNG cut inside its data stream: the header parses, the decoder refuses it."""
    data = _png_bytes(_rgb())
    return data[: len(data) // 2]


def _half_jpeg() -> bytes:
    """A JPEG cut where Pillow's own parse refuses it — ``OSError``, before cv2.

    Measured across 59 cut points in six formats: every file Pillow refused this
    way was refused by cv2 as well, so the upload is broken rather than merely
    unmeasurable.
    """
    image = np.zeros((64, 64, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = 200, 20, 30
    encoded, buffer = cv2.imencode(".jpg", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    data = buffer.tobytes()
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


def _vector(*, seed: int = 0, dim: int = EMBEDDING_DIM) -> np.ndarray:
    """A float32 unit vector shaped like the engine's own output."""
    vector = np.random.RandomState(seed).randn(dim)
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _face(*, seed: int = 0, dim: int = EMBEDDING_DIM) -> DetectedFace:
    return DetectedFace(embedding=_vector(seed=seed, dim=dim))


@dataclass
class StubEngine(InferenceEngine):
    """The engine boundary, with the detector's answer decided by the test.

    A real engine, minus the model: it is constructed the same way and overrides
    nothing but the two calls that would import dlib. ``detect`` records every
    image it is handed — that record is what the RGB test and the "rejected
    before the engine ran" assertions read — and the thread it ran on, which is
    what the test that pins the flow's blocking work off the event loop reads.
    ``embed`` is not part of this flow: ``detect`` already embeds what it finds,
    so encoding the same face a second time would be wasted work, and reaching
    for it is an error rather than a slower path.
    """

    faces: list[DetectedFace] = field(default_factory=list)
    failure: Exception | None = None
    images: list[np.ndarray] = field(default_factory=list)
    threads: list[int | None] = field(default_factory=list)

    def __post_init__(self) -> None:
        super().__init__()

    def initialize(self) -> None:
        """A no-op: the lifespan initializes the one engine the process builds."""

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        self.images.append(image)
        self.threads.append(threading.current_thread().ident)
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


@dataclass
class StubRepository:
    """The write the flow makes, recorded instead of executed.

    It stands in for ``database.repositories.upsert_embedding``: every call's
    arguments are kept so the tests can assert on what would have been written,
    and ``failure`` makes the "a database failure reports no success" path
    reachable without a database.
    """

    failure: Exception | None = None
    calls: list[dict[str, Any]] = field(default_factory=list)
    completed: bool = False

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
        self.calls.append(
            {
                "session": session,
                "user_id": user_id,
                "embedding": embedding,
                "model_name": model_name,
                "model_version": model_version,
                "preprocessing_version": preprocessing_version,
            }
        )
        # A real suspension: the flow must await the write, not schedule it.
        await asyncio.sleep(0)
        if self.failure is not None:
            raise self.failure
        self.completed = True


@dataclass
class StubScanRequester:
    """The flow's one call to the queue, recorded instead of sent.

    ``user_ids`` is what "a registration asks for exactly one scan, naming the
    user it registered" is read off. ``stored_by_then`` is the ordering half:
    the stub is given the repository it is about, and every call records whether
    the vector had been written by the time it was made — so an enqueue moved in
    front of the commit fails here instead of passing against a stub that
    answers happily either way. ``failure`` is what a queue that will not take
    the message does.
    """

    repository: StubRepository | None = None
    failure: Exception | None = None
    user_ids: list[uuid.UUID] = field(default_factory=list)
    stored_by_then: list[bool] = field(default_factory=list)

    async def __call__(self, user_id: uuid.UUID) -> None:
        self.user_ids.append(user_id)
        if self.repository is not None:
            self.stored_by_then.append(self.repository.completed)
        # A real suspension, like the write's: the flow must await this call,
        # not schedule it and answer before it has happened.
        await asyncio.sleep(0)
        if self.failure is not None:
            raise self.failure


@dataclass
class StallingScanRequester:
    """A queue that takes the call and then never answers — the stall a bound is for.

    The shape is a blackholed route or a stalled proxy rather than a refusal: the
    connection is accepted, so nothing raises, and the caller waits on an answer
    that is not coming. ``cancelled`` records whether the flow gave up on the
    call, which is the difference between a bound and a wait that happened to end.
    """

    stall_seconds: float
    user_ids: list[uuid.UUID] = field(default_factory=list)
    cancelled: bool = False

    async def __call__(self, user_id: uuid.UUID) -> None:
        self.user_ids.append(user_id)
        try:
            await asyncio.sleep(self.stall_seconds)
        except asyncio.CancelledError:
            self.cancelled = True
            raise


# A scenario builder: it arranges the doubles for one failure path and hands
# back the settings and the upload that path needs.
Prepare = Callable[[StubEngine, StubRepository], tuple[Config, UploadFile]]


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
def session() -> AsyncMock:
    return AsyncMock(spec=AsyncSession)


@pytest.fixture
def disk_writes(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    """Every attempt to put something on disk, recorded rather than prevented.

    Both halves are needed: a Python write goes through ``builtins.open``, and
    an image written by OpenCV goes through ``cv2.imwrite`` without ever
    touching it.
    """
    recorded: list[str] = []
    real_open = builtins.open

    def open_spy(file: Any, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if set(mode) & set("wax+"):
            recorded.append(f"open({file!r}, mode={mode!r})")
        return real_open(file, mode, *args, **kwargs)

    def imwrite_spy(path: Any, *args: Any, **kwargs: Any) -> bool:
        recorded.append(f"cv2.imwrite({path!r})")
        return True

    monkeypatch.setattr(builtins, "open", open_spy)
    monkeypatch.setattr(cv2, "imwrite", imwrite_spy)
    return recorded


async def _register(
    upload: UploadFile,
    *,
    engine: StubEngine,
    session: AsyncMock,
    settings: Config = config,
    scan_requester: signup.ScanRequester | None = None,
) -> signup.RegistrationResult:
    """One registration through the flow.

    The scan requester is optional here because most tests are about a refusal
    or a check that happens before the queue is reached at all; the tests that
    are about the scan pass their own. What stands in otherwise is a stub, never
    a client: nothing in this module may open a connection.
    """
    return await signup.register_face(
        upload,
        user_id=_USER_ID,
        engine=engine,
        session=session,
        settings=settings,
        scan_requester=StubScanRequester() if scan_requester is None else scan_requester,
    )


# ── Validation ────────────────────────────────────────────────────────────────


async def test_an_upload_over_the_size_limit_is_rejected_before_the_engine_runs(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    settings = config.model_copy(update={"max_image_size_mb": 1})

    with pytest.raises(ImageTooLargeError):
        await _register(
            _upload(b"\x00" * (_BYTES_PER_MB + 1)),
            engine=engine,
            session=session,
            settings=settings,
        )

    assert engine.images == []
    assert repository.calls == []


async def test_an_upload_at_the_size_limit_is_not_rejected_as_too_large(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The limit is a bound, not a threshold: the limit itself is allowed through.

    The bytes here are not an image, so the failure that comes back is the
    decode's — the size that could not be established — which is exactly what
    says the byte check let them past.
    """
    settings = config.model_copy(update={"max_image_size_mb": 1})

    with pytest.raises(UnknownImageSizeError):
        await _register(
            _upload(b"\x00" * _BYTES_PER_MB),
            engine=engine,
            session=session,
            settings=settings,
        )


async def test_an_image_over_the_pixel_limit_is_rejected(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    settings = config.model_copy(update={"max_image_pixels": 100})

    with pytest.raises(ImageTooManyPixelsError) as caught:
        await _register(
            _upload(_png_bytes(_rgb(size=16))),
            engine=engine,
            session=session,
            settings=settings,
        )

    assert caught.value.code == "image_too_many_pixels"
    assert engine.images == []
    assert repository.calls == []


async def test_an_image_at_the_pixel_limit_is_not_rejected(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The cap is a bound, not a threshold: exactly at it is allowed through.

    The same semantics as the byte limit, and the reason both sides are asserted
    here: a ``>=`` slip would refuse a photo at exactly the configured size, and
    only the at-the-cap half notices.
    """
    image = _png_bytes(_rgb(size=16))  # 16 x 16 = 256 pixels
    engine.faces = [_face(seed=1)]

    at_the_cap = config.model_copy(update={"max_image_pixels": 256})
    result = await _register(_upload(image), engine=engine, session=session, settings=at_the_cap)
    assert result.user_id == _USER_ID

    repository.calls.clear()
    one_pixel_over = config.model_copy(update={"max_image_pixels": 255})
    with pytest.raises(ImageTooManyPixelsError):
        await _register(_upload(image), engine=engine, session=session, settings=one_pixel_over)


async def test_an_oversize_header_is_refused_before_the_image_is_decoded(
    monkeypatch: pytest.MonkeyPatch,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    """The cap is applied to the declared size, before a decoder allocates a raster.

    The byte limit bounds the file, not what it expands to, so a small, heavily
    compressed image is refused on its header rather than after cv2 has already
    built the bitmap the cap exists to prevent. Decoding is spied on to make
    that ordering observable — the raster is allocated by the decoder, so
    "``imdecode`` never ran" is what "no raster was allocated" means here.
    """
    decoded: list[bytes] = []
    real_imdecode = cv2.imdecode

    def imdecode_spy(buffer: np.ndarray, *args: Any, **kwargs: Any) -> Any:
        decoded.append(buffer.tobytes())
        return real_imdecode(buffer, *args, **kwargs)

    monkeypatch.setattr(cv2, "imdecode", imdecode_spy)
    settings = config.model_copy(update={"max_image_pixels": 100})

    with pytest.raises(ImageTooManyPixelsError) as caught:
        await _register(
            _upload(_png_bytes(_rgb(size=16))),
            engine=engine,
            session=session,
            settings=settings,
        )

    assert caught.value.code == "image_too_many_pixels"
    assert decoded == []
    assert engine.images == []
    assert repository.calls == []


@pytest.mark.parametrize("data", [b"this is not an image", b"", b"\x89PNG truncated"])
async def test_bytes_whose_size_cannot_be_established_are_rejected_with_their_own_code(
    data: bytes, engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The pixel cap could not answer for these, so they are refused, not decoded.

    They decode to nothing anyway, but that is not the reason for the refusal and
    not what the client is told: the size could not be established, so nothing
    bounded the raster they would have become. The distinction matters on a
    format cv2 *does* decode and Pillow does not, where passing the file down
    would allocate an unbounded bitmap.
    """
    with pytest.raises(UnknownImageSizeError) as caught:
        await _register(_upload(data), engine=engine, session=session)

    assert caught.value.code == "unknown_image_size"
    assert engine.images == []
    assert repository.calls == []


@pytest.mark.parametrize(
    "data",
    [
        pytest.param(_half_png(), id="png-cut-in-its-data"),
        pytest.param(_half_jpeg(), id="jpeg-cut-in-its-header"),
    ],
)
async def test_a_body_the_decoder_cannot_read_is_rejected_as_unreadable(
    data: bytes, engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The data does not decode, which is the separation from the failure above.

    A PNG cut inside its data stream reaches the decoder and comes back refused;
    a JPEG cut where Pillow's own parse refuses it never gets that far. Both are
    about the file — the parser identified the format and found it broken, or
    the cap answered and the decoder refused — so both are ``unreadable_image``
    rather than ``unknown_image_size``, which is about what could not be
    measured.
    """
    with pytest.raises(UnreadableImageError) as caught:
        await _register(_upload(data), engine=engine, session=session)

    assert caught.value.code == "unreadable_image"
    assert engine.images == []
    assert repository.calls == []


async def test_a_decoder_that_runs_out_of_memory_is_reported_as_a_server_failure(
    monkeypatch: pytest.MonkeyPatch,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    """The upload is fine; the machine could not build the raster this time.

    A client-side refusal would be a lie and a retry would be pointless: there is
    its own failure for it, the one this layer maps to 503, because the same
    request may well succeed on a less-loaded server.
    """
    monkeypatch.setattr(cv2, "imdecode", _out_of_memory_decoder)

    with pytest.raises(DecoderOutOfMemoryError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "decoder_out_of_memory"
    assert engine.images == []
    assert repository.calls == []


async def test_zero_detected_faces_is_a_rejected_registration(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    engine.faces = []

    with pytest.raises(NoFaceDetectedError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "no_face_detected"
    # The image did reach the detector — this is a detection result, not a
    # check that never ran.
    assert len(engine.images) == 1
    assert repository.calls == []


async def test_two_detected_faces_are_rejected_and_no_face_is_arbitrarily_selected(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """Which of two faces is "the user" is not a question this flow may answer.

    Picking the largest, the first or the most confident one would register a
    stranger's face under the user's id whenever a photo holds two people. The
    registration is refused instead; the user retakes the photo.
    """
    engine.faces = [_face(seed=1), _face(seed=2)]

    with pytest.raises(MultipleFacesDetectedError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "multiple_faces_detected"
    assert repository.calls == []


async def test_exactly_one_face_passes_validation_and_is_persisted(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    face = _face(seed=3)
    engine.faces = [face]

    result = await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert result.user_id == _USER_ID
    assert len(repository.calls) == 1
    assert np.array_equal(repository.calls[0]["embedding"], face.embedding)


async def test_the_engine_receives_the_decoded_image_as_rgb(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The engine takes RGB and does not convert; a BGR array would change the vector.

    The upload is a PNG, which cv2 decodes to BGR. The channel order the engine
    is handed is therefore the flow's decision, and it is the difference between
    a blue-dominant and a red-dominant reading of the same pixels.
    """
    image = _rgb(red=200, green=20, blue=30)
    engine.faces = [_face(seed=1)]

    await _register(_upload(_png_bytes(image)), engine=engine, session=session)

    assert len(engine.images) == 1
    received = engine.images[0]
    assert np.array_equal(received, image)
    assert not np.array_equal(received, cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert received[0, 0].tolist() == [200, 20, 30]


async def test_the_blocking_work_runs_off_the_event_loop(
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The decode and the detection run on a thread, not on the loop that serves the probes.

    Both are C calls that do not yield — ``cv2.imdecode`` and dlib's detector —
    and this process answers ``/healthz`` and ``/ready`` on the same event loop
    it runs registrations on, with a ten-second probe timeout: work left on the
    loop makes every other request wait for one photo, and a large upload can
    get the container restarted while it is being decoded, mid-write. The
    consumer runs this same work on a thread for the same reason
    (``indexer/sqs.py``), so the two paths are one rule applied twice.

    The thread is recorded rather than timed. How long the loop was held is a
    property of the scheduler this test cannot measure without a clock and a
    flake budget; which thread a call ran on is the fact the fix is about.
    """
    loop_thread = threading.current_thread().ident
    decode_threads: list[int | None] = []
    real_decode = signup._decode_rgb

    def recording_decode(data: bytes, settings: Config) -> np.ndarray:
        decode_threads.append(threading.current_thread().ident)
        return real_decode(data, settings)

    monkeypatch.setattr(signup, "_decode_rgb", recording_decode)
    engine.faces = [_face(seed=1)]

    await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert decode_threads, "the decode was never reached"
    assert decode_threads[0] != loop_thread, "the decode ran on the event loop"
    assert engine.threads, "the detection was never reached"
    assert engine.threads[0] != loop_thread, "the detection ran on the event loop"
    assert len(repository.calls) == 1


async def test_the_upload_is_closed_when_the_registration_succeeds(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    engine.faces = [_face(seed=1)]
    upload = _upload(_png_bytes(_rgb()))

    await _register(upload, engine=engine, session=session)

    assert upload.file.closed


def _over_the_size_limit(
    engine: StubEngine, repository: StubRepository
) -> tuple[Config, UploadFile]:
    return config.model_copy(update={"max_image_size_mb": 1}), _upload(
        b"\x00" * (_BYTES_PER_MB + 1)
    )


def _an_unmeasurable_image(
    engine: StubEngine, repository: StubRepository
) -> tuple[Config, UploadFile]:
    return config, _upload(b"this is not an image")


def _over_the_pixel_limit(
    engine: StubEngine, repository: StubRepository
) -> tuple[Config, UploadFile]:
    return config.model_copy(update={"max_image_pixels": 100}), _upload(_png_bytes(_rgb(size=16)))


def _no_face(engine: StubEngine, repository: StubRepository) -> tuple[Config, UploadFile]:
    engine.faces = []
    return config, _upload(_png_bytes(_rgb()))


def _several_faces(engine: StubEngine, repository: StubRepository) -> tuple[Config, UploadFile]:
    engine.faces = [_face(seed=1), _face(seed=2)]
    return config, _upload(_png_bytes(_rgb()))


def _a_bad_vector(engine: StubEngine, repository: StubRepository) -> tuple[Config, UploadFile]:
    engine.faces = [_face(seed=1, dim=EMBEDDING_DIM // 2)]
    return config, _upload(_png_bytes(_rgb()))


def _a_broken_engine(engine: StubEngine, repository: StubRepository) -> tuple[Config, UploadFile]:
    engine.failure = InferenceError("the model is unavailable")
    return config, _upload(_png_bytes(_rgb()))


def _a_broken_database(engine: StubEngine, repository: StubRepository) -> tuple[Config, UploadFile]:
    engine.faces = [_face(seed=1)]
    repository.failure = SQLAlchemyError("the write failed")
    return config, _upload(_png_bytes(_rgb()))


@pytest.mark.parametrize(
    "prepare",
    [
        pytest.param(_over_the_size_limit, id="over-size-limit"),
        pytest.param(_an_unmeasurable_image, id="unmeasurable-image"),
        pytest.param(_over_the_pixel_limit, id="over-pixel-limit"),
        pytest.param(_no_face, id="no-face"),
        pytest.param(_several_faces, id="several-faces"),
        pytest.param(_a_bad_vector, id="bad-vector"),
        pytest.param(_a_broken_engine, id="broken-engine"),
        pytest.param(_a_broken_database, id="broken-database"),
    ],
)
async def test_the_upload_is_closed_on_every_failure_path(
    prepare: Prepare,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    """Every exit closes the upload, not only the happy one.

    Starlette spools a large upload to a temporary file. Nothing that outlives
    the request may hold image bytes, and a file handle the flow never releases
    survives for as long as anything references the upload.
    """
    settings, upload = prepare(engine, repository)

    with pytest.raises(SignupError):
        await _register(upload, engine=engine, session=session, settings=settings)

    assert upload.file.closed


# ── Persistence ───────────────────────────────────────────────────────────────


async def test_success_is_reported_only_after_the_repository_write_completes(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    engine.faces = [_face(seed=1)]

    result = await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    # ``upsert_embedding`` commits before returning (its own commit, ruling R26),
    # so a result handed back here means a durable row — not one still pending.
    assert repository.completed is True
    assert isinstance(result, signup.RegistrationResult)
    assert result.user_id == _USER_ID


async def test_a_database_failure_reports_a_failure_and_no_success(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    engine.faces = [_face(seed=1)]
    repository.failure = SQLAlchemyError("the write failed")

    with pytest.raises(PersistenceFailedError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "persistence_failed"
    assert repository.completed is False
    # One attempt: the image is not a retry token and a failed write is not
    # replayed behind the user's back.
    assert len(repository.calls) == 1


async def test_an_inference_failure_leaves_no_row_and_reports_no_success(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    engine.failure = InferenceError("the model is unavailable")

    with pytest.raises(InferenceFailedError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "inference_failed"
    assert isinstance(caught.value.__cause__, InferenceError)
    assert repository.calls == []


@pytest.mark.parametrize("bad_value", [np.nan, np.inf])
async def test_a_non_finite_vector_is_rejected_before_persistence(
    bad_value: float, engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    vector = _vector(seed=1)
    vector[0] = bad_value
    engine.faces = [DetectedFace(embedding=vector)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "invalid_embedding"
    assert repository.calls == []


@pytest.mark.parametrize(
    "embedding",
    [
        pytest.param(_vector(seed=1, dim=EMBEDDING_DIM // 2), id="wrong-dimension"),
        pytest.param(cast("np.ndarray", "not a vector at all"), id="not-a-vector"),
    ],
)
async def test_a_vector_the_index_cannot_hold_is_rejected_before_persistence(
    embedding: np.ndarray, engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The engine validates its own output, but this flow does not own the engine.

    A vector the column cannot hold fails as a rejected registration here,
    before a write that would come back as a database error over the user's
    registration.
    """
    engine.faces = [DetectedFace(embedding=embedding)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "invalid_embedding"
    assert repository.calls == []


async def test_a_zero_norm_vector_is_rejected_before_persistence(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """A zero vector has no direction, so a cosine distance against it is undefined.

    The engine refuses one at its own boundary, but this flow does not own the
    engine it is handed — the same reason a wrong shape and a NaN are checked
    here rather than assumed away.
    """
    engine.faces = [DetectedFace(embedding=np.zeros(EMBEDDING_DIM, dtype=np.float32))]

    with pytest.raises(InvalidEmbeddingError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "invalid_embedding"
    assert repository.calls == []


async def test_a_vector_that_stores_as_all_zeros_is_rejected_before_persistence(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The guard is on what the column stores — float32 — not on the float64 that arrived.

    Every element of this vector is non-zero as a float64 and zero as the
    float32 the ``vector(128)`` column holds, so a test written before the cast
    passes it and the row is stored as an all-zero vector. pgvector's cosine
    distance against one is NaN, and ``nearest_users`` drops a NaN silently
    (``row.distance <= max_distance`` is false for it): the registration would
    succeed and the user would never match anything, with no failed job, no
    error and no dead-letter entry to say so.
    """
    underflowing = np.full(EMBEDDING_DIM, 1e-50)  # float64, as an engine may hand it over
    # The premise, measured here rather than assumed: this is a vector the
    # float64 test calls non-zero and the stored value calls zero.
    assert underflowing.any(), "every element must be non-zero before the cast"
    assert not underflowing.astype(np.float32).any(), "and all of them must underflow"

    engine.faces = [DetectedFace(embedding=underflowing)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "invalid_embedding"
    assert repository.calls == []


async def test_a_vector_whose_squares_underflow_is_rejected_before_persistence(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """A vector can survive the cast to float32 and still be one the index cannot answer for.

    Every element here is a non-zero float32, so a test of the stored *values*
    passes it and the row is written. But pgvector's cosine distance accumulates
    the squares in float32 too, and ``(1e-30) ** 2`` is below the smallest
    float32 there is: this row sits 0 away from all forty dlib-shaped unit
    vectors it was queried with — a perfect match with every face — and NaN away
    from itself, measured against the deployment's pgvector (0.8.7). The
    registration would succeed and the user would match everyone or nobody,
    depending on which way the arithmetic fell, with nothing to say so.
    """
    degenerate = np.full(EMBEDDING_DIM, 1e-30)  # float64, as an engine may hand it over
    stored = degenerate.astype(np.float32)
    # The premise, measured here rather than assumed: this is a vector a check of
    # the stored values calls non-zero and the index cannot answer for.
    assert stored.any(), "every element must still be a non-zero float32"
    assert float(np.linalg.norm(stored)) == 0.0, "and the sum of their squares must vanish"

    engine.faces = [DetectedFace(embedding=degenerate)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert caught.value.code == "invalid_embedding"
    assert repository.calls == []


async def test_a_second_registration_writes_again_under_the_same_key(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """Both writes go to the same primary key; the repository replaces on conflict.

    What this pins is that the flow always writes — it neither refuses a second
    registration nor inserts under a new key. The replacement itself is
    ``upsert_embedding``'s ON CONFLICT, covered by the repository's own tests.
    """
    engine.faces = [_face(seed=1)]
    await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    engine.faces = [_face(seed=2)]
    await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert [call["user_id"] for call in repository.calls] == [_USER_ID, _USER_ID]
    assert not np.array_equal(repository.calls[0]["embedding"], repository.calls[1]["embedding"])


async def test_only_the_embedding_is_handed_to_persistence(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The image is never persisted, never stored and never used as a retry token.

    The write carries the vector and the identity of what produced it — nothing
    that could reconstruct a face. The flow has no storage client to hand the
    image to at all.
    """
    face = _face(seed=4)
    engine.faces = [face]

    await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert len(repository.calls) == 1
    call = repository.calls[0]
    assert set(call) == {
        "session",
        "user_id",
        "embedding",
        "model_name",
        "model_version",
        "preprocessing_version",
    }
    assert call["session"] is session
    assert call["user_id"] == _USER_ID
    assert np.asarray(call["embedding"]).shape == (EMBEDDING_DIM,)
    assert all(not isinstance(value, (bytes, bytearray)) for value in call.values())


async def test_the_embedding_identity_is_recorded_from_config_on_every_write(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The triple describes the vector actually stored, so a re-index is a choice.

    What is recorded for the preprocessing version is the **derived** one: the
    configured base with the detection model and jitter count composed onto it,
    because those two settings move the encoding and would otherwise change the
    vectors while the recorded identity stood still. The base the fixture set is
    kept in front of them, so a change with no knob behind it is still
    expressible.
    """
    settings = config.model_copy(
        update={
            "face_model_name": "dlib_face_recognition_resnet_model_v1",
            "face_model_version": "9.9",
            "face_preprocessing_version": "2.0",
        }
    )
    engine.faces = [_face(seed=1)]

    await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session, settings=settings)

    call = repository.calls[0]
    assert call["model_name"] == settings.face_model_name
    assert call["model_version"] == settings.face_model_version
    assert call["preprocessing_version"] == settings.recorded_preprocessing_version
    assert call["preprocessing_version"] == "2.0+det=hog+jit=1"


# ── The retroactive scan a registration asks for ──────────────────────────────


async def test_a_registration_asks_for_one_scan_naming_the_user_it_registered(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """A user who registers after an event must still see that event's photographs.

    The message is the only thing that asks for the scan, so exactly one has to
    be sent, and it has to name the user this registration was for: a second
    request would scan the table twice for one answer, and a request naming
    somebody else would look for faces the caller never registered.
    """
    engine.faces = [_face(seed=3)]
    requester = StubScanRequester(repository=repository)

    result = await _register(
        _upload(_png_bytes(_rgb())),
        engine=engine,
        session=session,
        scan_requester=requester,
    )

    assert result.user_id == _USER_ID
    assert requester.user_ids == [_USER_ID]


async def test_the_scan_is_asked_for_after_the_vector_is_stored(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """The message asks the worker to match a vector, so the vector comes first.

    A message sent before the commit asks about a row that may never exist —
    the write can still fail, and what is left is a scan for a user who is not
    registered. The stub records what the write had done by the time it was
    called, which is the ordering asserted here rather than the absence of an
    exception.
    """
    engine.faces = [_face(seed=3)]
    requester = StubScanRequester(repository=repository)

    await _register(
        _upload(_png_bytes(_rgb())),
        engine=engine,
        session=session,
        scan_requester=requester,
    )

    # The positive control first: the write did complete, so ``stored_by_then``
    # is a reading of the order rather than of a flow that stored nothing.
    assert repository.completed is True
    assert requester.stored_by_then == [True]


@pytest.mark.parametrize(
    "failure",
    [
        pytest.param(
            EndpointConnectionError(endpoint_url="http://localhost:4566"),
            id="a-queue-client-failure",
        ),
        pytest.param(RuntimeError("the queue client is not usable"), id="anything-else"),
    ],
)
async def test_a_scan_request_that_could_not_be_sent_leaves_the_registration_successful(
    failure: Exception,
    caplog: pytest.LogCaptureFixture,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    """A missed scan is a missed scan, not a failed registration.

    The vector is stored by the time the queue is asked, so the user *is*
    registered: a queue that is down must not turn that into a failed
    registration. Nothing may escape from the enqueue — whatever it raised — and
    the failure is a record instead. Both halves of that record are asserted:
    the failure's type reaches the log, and its *text* does not, because a
    botocore error renders the request it failed, credentials included.
    """
    engine.faces = [_face(seed=3)]
    requester = StubScanRequester(failure=failure)

    with caplog.at_level(logging.WARNING):
        result = await _register(
            _upload(_png_bytes(_rgb())),
            engine=engine,
            session=session,
            scan_requester=requester,
        )

    assert result.user_id == _USER_ID
    assert repository.completed is True  # the registration stands
    assert requester.user_ids == [_USER_ID]  # and the scan was actually asked for

    warnings = [
        record
        for record in caplog.records
        if record.name == "api.signup" and record.levelno == logging.WARNING
    ]
    assert warnings, "the enqueue failed and nothing said so"
    messages = [record.getMessage() for record in caplog.records]
    assert any(type(failure).__name__ in message for message in messages)
    # The type and never the text: a queue-client failure renders the request it
    # failed, and for a signing failure that request is the credential scope.
    assert all(str(failure) not in message for message in messages)


async def test_a_refused_registration_asks_for_no_scan(
    engine: StubEngine, repository: StubRepository, session: AsyncMock
) -> None:
    """Nothing was stored, so there is nothing to ask about — and no message sent.

    An enqueue that ran before the checks passed would send a request for a
    registration that never happened, which the worker would then scan for and
    find nothing.
    """
    engine.faces = []  # no face in the photo: the registration is refused
    requester = StubScanRequester(repository=repository)

    with pytest.raises(NoFaceDetectedError):
        await _register(
            _upload(_png_bytes(_rgb())),
            engine=engine,
            session=session,
            scan_requester=requester,
        )

    assert requester.user_ids == []
    assert repository.completed is False


async def test_a_scan_request_that_never_answers_cannot_hold_the_registration(
    caplog: pytest.LogCaptureFixture,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    """The send is awaited before the 201, so an unbounded one is an unbounded answer.

    A queue endpoint that accepts the connection and then says nothing is the
    state a client with botocore's own defaults treats as ordinary: a minute to
    connect, a minute to read, and retries on top, so the user's registration
    would stand behind the client's whole budget before the flow got to answer.
    Swallowing the failure is not enough on its own — what reaches the user is
    the *latency* — so the flow bounds the await itself, and what it must leave
    behind is the shape the swallow already gives: the vector stays, the answer
    stands, and the record names the failure's type.

    The stall is longer than the flow's own bound (5 seconds), so a flow without
    one waits it out in full and the elapsed assertion is what says so; the
    second of slack over the bound is the scheduler's, which is what makes this a
    reading of the bound rather than a flake. What was given up on is asserted
    too, so a stall that merely ended is not read as a bound.
    """
    engine.faces = [_face(seed=3)]
    requester = StallingScanRequester(stall_seconds=7.0)
    started = time.monotonic()

    with caplog.at_level(logging.WARNING):
        result = await _register(
            _upload(_png_bytes(_rgb())),
            engine=engine,
            session=session,
            scan_requester=requester,
        )

    elapsed = time.monotonic() - started
    assert result.user_id == _USER_ID
    assert repository.completed is True  # the registration stands
    assert requester.user_ids == [_USER_ID]  # and the scan was actually asked for
    assert elapsed < 6.0, f"the registration waited {elapsed:.1f}s on a stalled queue"
    assert requester.cancelled is True, "the send was waited out rather than given up on"

    warnings = [
        record
        for record in caplog.records
        if record.name == "api.signup" and record.levelno == logging.WARNING
    ]
    assert warnings, "the send timed out and nothing said so"
    assert any("TimeoutError" in record.getMessage() for record in warnings)


# ── Privacy ───────────────────────────────────────────────────────────────────


async def test_nothing_is_written_to_disk_when_a_registration_succeeds(
    engine: StubEngine, repository: StubRepository, session: AsyncMock, disk_writes: list[str]
) -> None:
    engine.faces = [_face(seed=1)]

    await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert disk_writes == []


async def test_nothing_is_written_to_disk_when_a_registration_is_rejected(
    engine: StubEngine, repository: StubRepository, session: AsyncMock, disk_writes: list[str]
) -> None:
    engine.faces = []

    with pytest.raises(NoFaceDetectedError):
        await _register(_upload(_png_bytes(_rgb())), engine=engine, session=session)

    assert disk_writes == []
    assert repository.calls == []


def _assert_not_logged(caplog: pytest.LogCaptureFixture, *needles: object) -> None:
    """Nothing in the captured records carries a needle, in any of its shapes.

    Bytes reach a log line by accident as an interpolated ``b'\\x89PNG...'``, as
    hex, or as a list of integers.

    A vector reaches one through numpy's own rendering — ``"%s"`` and an
    f-string both call ``str``, ``"%r"`` calls ``repr`` — so those two forms are
    checked as well as the plain list, under **both** dtypes the flow holds a
    vector in. The flow widens the engine's float32 through
    ``np.asarray(..., dtype=np.float64)`` before it stores one, but the raw
    float32 stays reachable as ``face.embedding`` for as long as ``_register``
    runs, and numpy renders the two dtypes differently, so neither dtype's
    rendering implies the other's.
    """
    messages = [record.getMessage() for record in caplog.records]
    for needle in needles:
        if isinstance(needle, (bytes, bytearray)):
            raw = bytes(needle)
            rendered = [repr(raw), raw.hex(), str(list(raw)), str(list(raw[:32]))]
        else:
            vector = np.asarray(needle, dtype=np.float64)
            engine_vector = np.asarray(needle, dtype=np.float32)
            rendered = [
                repr(vector),
                str(vector),
                str(vector.tolist()),
                repr(engine_vector),
                str(engine_vector),
            ]
        for text in rendered:
            assert all(text not in message for message in messages), (
                f"a log record carries data it must not: {text[:60]!r}"
            )


async def test_no_image_bytes_or_embedding_reach_the_log_when_a_registration_succeeds(
    caplog: pytest.LogCaptureFixture,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    data = _png_bytes(_rgb())
    face = _face(seed=5)
    engine.faces = [face]

    with caplog.at_level(logging.DEBUG):
        await _register(_upload(data), engine=engine, session=session)

    # A positive control: the assertions below pass trivially over an empty
    # record list, and a success logs the one line this flow emits. The failure
    # paths are different — they log nothing at all, by design.
    assert caplog.records
    _assert_not_logged(caplog, data, face.embedding)


async def test_no_image_bytes_or_embedding_reach_the_log_when_a_registration_fails(
    caplog: pytest.LogCaptureFixture,
    engine: StubEngine,
    repository: StubRepository,
    session: AsyncMock,
) -> None:
    data = _png_bytes(_rgb())
    face = _face(seed=6)
    engine.faces = [face]
    repository.failure = SQLAlchemyError("the write failed")

    with caplog.at_level(logging.DEBUG):
        with pytest.raises(PersistenceFailedError):
            await _register(_upload(data), engine=engine, session=session)

    _assert_not_logged(caplog, data, face.embedding)


def test_every_failure_carries_a_distinct_machine_readable_code() -> None:
    """The route in Task 8 maps these codes to responses; they are a contract."""
    codes = [
        ImageTooLargeError.code,
        ImageTooManyPixelsError.code,
        UnreadableImageError.code,
        UnknownImageSizeError.code,
        DecoderOutOfMemoryError.code,
        NoFaceDetectedError.code,
        MultipleFacesDetectedError.code,
        InvalidEmbeddingError.code,
        InferenceFailedError.code,
        PersistenceFailedError.code,
    ]

    assert codes == [
        "image_too_large",
        "image_too_many_pixels",
        "unreadable_image",
        "unknown_image_size",
        "decoder_out_of_memory",
        "no_face_detected",
        "multiple_faces_detected",
        "invalid_embedding",
        "inference_failed",
        "persistence_failed",
    ]
    assert all(
        issubclass(error, SignupError)
        for error in (
            ImageTooLargeError,
            ImageTooManyPixelsError,
            UnreadableImageError,
            UnknownImageSizeError,
            DecoderOutOfMemoryError,
            NoFaceDetectedError,
            MultipleFacesDetectedError,
            InvalidEmbeddingError,
            InferenceFailedError,
            PersistenceFailedError,
        )
    )
