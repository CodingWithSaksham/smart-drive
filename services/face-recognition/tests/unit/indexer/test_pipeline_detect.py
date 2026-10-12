"""Unit tests for the decode-and-detect stage in ``indexer/pipeline``.

The engine is stubbed, so nothing here builds dlib or reads a photograph: the
tests decide what the detector finds and which vector each face comes with. What
is under test is this stage's own decisions — the order of its checks, the colour
order the engine is handed, and what happens to a face whose vector the index
cannot hold.

Those decisions are the ones the module this replaces got wrong. It guessed a
colour order from the channel means, logged a wrong-sized or non-finite vector
and returned it anyway, and answered with vectors that had no association to the
faces they came from. A dropped or misattributed vector reads downstream as
"this face matched nobody", which is the one outcome that must not happen by
accident.
"""

from __future__ import annotations

import builtins
import gc
import inspect
import traceback
import weakref
from dataclasses import dataclass, field
from typing import Any, cast

import cv2
import numpy as np
import pytest
from PIL import Image

from config import Config, config
from imaging.decode import DecoderOutOfMemory
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceEngine, InferenceError
from indexer.pipeline import (
    DecoderOutOfMemoryError,
    ImageTooManyPixelsError,
    InvalidEmbeddingError,
    InvalidImageError,
    PipelineError,
    UnknownImageSizeError,
    detect_faces,
)

pytestmark = pytest.mark.unit

_BOX = (10, 90, 80, 20)  # dlib's order: top, right, bottom, left
_OTHER_BOX = (100, 190, 180, 120)
_SIDE = 16  # the fixture image is 16x16, so 256 pixels


# ── Fixtures and doubles ──────────────────────────────────────────────────────


def _rgb(*, red: int = 200, green: int = 20, blue: int = 30, size: int = _SIDE) -> np.ndarray:
    """A solid ``HxWx3`` RGB image whose three channels all differ.

    Differing values are the point: an image with equal channels looks the same
    after a BGR swap, so the colour-order test would pass whatever the stage did.
    """
    image = np.zeros((size, size, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = red, green, blue
    return image


def _png_bytes(image: np.ndarray) -> bytes:
    """``image`` (RGB) as the bytes the storage adapter would hand over.

    ``imencode`` writes BGR like every other cv2 encoder, so converting first is
    what makes the decode-and-convert round trip return exactly ``image``. PNG
    because it is lossless: the channel assertions compare exact values.
    """
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _hdr_bytes(image: np.ndarray) -> bytes:
    """``image`` as Radiance HDR — a format Pillow cannot identify.

    cv2 both writes and reads ``.hdr`` and Pillow has no reader for it, so this
    is the shape of a file the pixel cap cannot answer for: the shared decode
    refuses it rather than handing cv2 something nothing has bounded.
    """
    encoded, buffer = cv2.imencode(".hdr", image.astype(np.float32) / 255.0)
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _half_png_bytes() -> bytes:
    """A PNG truncated inside its data stream: the header parses, the image does not."""
    data = _png_bytes(_rgb())
    return data[: len(data) // 2]


def _half_jpeg_bytes() -> bytes:
    """A JPEG cut where Pillow's *parse* is what refuses it — ``OSError``, not a decode.

    The JPEG handler reads past the marker it identifies the format by, so a cut
    file raises from ``Image.open`` itself, and that refusal has to be typed here
    rather than escaping as a bare ``OSError``.
    """
    image = np.zeros((64, 64, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = 200, 20, 30
    encoded, buffer = cv2.imencode(".jpg", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    data = buffer.tobytes()
    return data[: len(data) // 2]


def _out_of_memory_decoder(*args: Any, **kwargs: Any) -> Any:
    """A decoder failing the way cv2 fails when the raster will not fit.

    The status is cv2's own, set on the exception because a constructed
    ``cv2.error`` inherits whatever the last real one left behind. The shared
    module's own test drives the genuine allocation failure under a capped
    address space; this one is here to pin the mapping this layer adds to it.
    """
    error = cv2.error("Failed to allocate 147000000 bytes")
    error.code = cv2.Error.StsNoMem
    raise error


def _vector(*, seed: int = 0, dim: int = EMBEDDING_DIM) -> np.ndarray:
    """A float32 unit vector shaped like the engine's own output."""
    vector = np.random.RandomState(seed).randn(dim)
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _face(index: int = 0, *, seed: int = 0, dim: int = EMBEDDING_DIM) -> DetectedFace:
    """One detected face, with a vector the index can hold."""
    bbox = _BOX if index % 2 == 0 else _OTHER_BOX
    return DetectedFace(index=index, bbox=bbox, embedding=_vector(seed=seed, dim=dim))


@dataclass
class StubEngine(InferenceEngine):
    """The engine boundary, with the detector's answer decided by the test.

    A real engine, minus the model: it is constructed the same way and overrides
    nothing but the two calls that would import dlib. ``detect`` records every
    image it is handed — that record is what the RGB test and the
    "the engine never ran" assertions read — and answers with the faces, or the
    failure, the test arranged.
    """

    faces: list[DetectedFace] = field(default_factory=list)
    failure: Exception | None = None
    images: list[np.ndarray] = field(default_factory=list)

    def __post_init__(self) -> None:
        super().__init__()

    def initialize(self) -> None:
        """A no-op: the lifespan initializes the one engine the process builds."""

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        self.images.append(image)
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


@pytest.fixture
def engine() -> StubEngine:
    return StubEngine()


@pytest.fixture
def settings() -> Config:
    """The service's settings, with a pixel cap the small fixtures fit under."""
    return config.model_copy(update={"max_image_pixels": 1_000_000})


@pytest.fixture
def disk_writes(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    """Every attempt to put something on disk, recorded rather than prevented.

    Both halves are needed: a Python write goes through ``builtins.open``, and a
    crop written by OpenCV goes through ``cv2.imwrite`` without ever touching it.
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


@pytest.fixture
def decode_spy(monkeypatch: pytest.MonkeyPatch) -> list[int]:
    """Every ``cv2.imdecode`` call, recorded — the refusal-order assertions read this.

    "The decoder never ran" is what "no raster was allocated" means: the raster
    is built inside ``imdecode``, so a refusal that happens after this list has
    an entry in it happened after the bitmap existed.
    """
    calls: list[int] = []
    real_imdecode = cv2.imdecode

    def spy(buffer: np.ndarray, *args: Any, **kwargs: Any) -> Any:
        calls.append(buffer.size)
        return real_imdecode(buffer, *args, **kwargs)

    monkeypatch.setattr(cv2, "imdecode", spy)
    return calls


# ── The failure taxonomy ──────────────────────────────────────────────────────


@pytest.mark.parametrize(
    ("error", "code"),
    [
        (InvalidImageError, "invalid_image"),
        (UnknownImageSizeError, "unknown_image_size"),
        (ImageTooManyPixelsError, "image_too_many_pixels"),
        (InvalidEmbeddingError, "invalid_embedding"),
    ],
)
def test_every_permanent_failure_is_typed_permanent_and_named(
    error: type[PipelineError], code: str
) -> None:
    """The consumer classifies by the type it caught and records the code.

    These four are deterministic — bytes that will not decode, a size that cannot
    be established, a header past the cap and a vector the index cannot hold all
    answer the same way on a redelivery — so a retry buys nothing and the
    message is deleted instead. The two failures that are *not* this family's to
    report are the engine's own and the decoder's memory failure, and the module
    documents the polarity the consumer applies to each.
    """
    assert issubclass(error, PipelineError)
    assert PipelineError.permanent is True
    assert error.permanent is True
    assert error.code == code


def test_the_decode_memory_failure_is_the_one_that_is_retryable() -> None:
    """A machine that could not give the decoder the raster is not a verdict on the photo.

    The same bytes may decode on a worker holding fewer rasters, so this failure
    says ``permanent = False`` — the shape ``TransientStorageError`` sets, and
    the whole claim a consumer reads off the type. Marking it permanent would
    discard a user's photo on evidence about the machine.
    """
    assert issubclass(DecoderOutOfMemoryError, PipelineError)
    assert DecoderOutOfMemoryError.code == "decoder_out_of_memory"
    assert DecoderOutOfMemoryError.permanent is False


def test_the_failure_codes_are_distinct() -> None:
    codes = {
        InvalidImageError.code,
        UnknownImageSizeError.code,
        ImageTooManyPixelsError.code,
        InvalidEmbeddingError.code,
        DecoderOutOfMemoryError.code,
    }

    assert len(codes) == 5


# ── Detection and per-face embedding ──────────────────────────────────────────


def test_no_faces_is_an_empty_result_not_a_failure(engine: StubEngine, settings: Config) -> None:
    """A photo nobody is in is a no-match outcome, not a job that failed."""
    engine.faces = []

    assert detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings) == []


def test_one_face_produces_one_embedding(engine: StubEngine, settings: Config) -> None:
    face = _face(seed=1)
    engine.faces = [face]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert faces == [face]
    assert faces[0] is face  # the engine's own object, not a copy of it
    assert faces[0].index == face.index
    assert faces[0].bbox == face.bbox
    assert np.array_equal(faces[0].embedding, face.embedding)


def test_several_faces_produce_one_independent_embedding_each(
    engine: StubEngine, settings: Config
) -> None:
    engine.faces = [_face(index=index, seed=index) for index in range(3)]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert len(faces) == 3
    for face, source in zip(faces, engine.faces, strict=True):
        assert np.array_equal(face.embedding, source.embedding)
    assert not np.array_equal(faces[0].embedding, faces[1].embedding)
    assert not np.array_equal(faces[1].embedding, faces[2].embedding)


def test_every_detected_face_is_processed_not_only_the_first(
    engine: StubEngine, settings: Config
) -> None:
    """Every face in the photo is embedded, not just the first one found.

    A stage that stopped at the first vector would read downstream as a photo
    with one person in it, and everyone else in it would match nobody.
    """
    engine.faces = [_face(index=index, seed=index) for index in range(6)]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert [face.index for face in faces] == [0, 1, 2, 3, 4, 5]
    assert len({face.embedding.tobytes() for face in faces}) == 6


def test_there_is_no_maximum_face_count_in_application_logic(
    engine: StubEngine, settings: Config
) -> None:
    """A crowd is neither refused nor truncated: there is no cap to trip."""
    engine.faces = [_face(index=index, seed=index) for index in range(64)]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert len(faces) == 64
    assert [face.index for face in faces] == list(range(64))


def test_each_embedding_keeps_its_source_face_index(engine: StubEngine, settings: Config) -> None:
    """The index is the value the stored ``face_index`` and the result refer to.

    It is kept exactly as the engine reported it — the stage neither renumbers
    the faces nor reorders them — because a vector attributed to another
    position in the photo is a match against the wrong person.
    """
    first, second, third = _vector(seed=1), _vector(seed=2), _vector(seed=3)
    engine.faces = [
        DetectedFace(index=2, bbox=_BOX, embedding=third),
        DetectedFace(index=0, bbox=_OTHER_BOX, embedding=first),
        DetectedFace(index=1, bbox=_BOX, embedding=second),
    ]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert [face.index for face in faces] == [2, 0, 1]
    assert np.array_equal(faces[0].embedding, third)
    assert np.array_equal(faces[1].embedding, first)
    assert np.array_equal(faces[2].embedding, second)


# ── The engine's vectors are checked, not trusted ─────────────────────────────


def test_a_wrong_dimension_embedding_fails_the_job(engine: StubEngine, settings: Config) -> None:
    """Regression: the stage this replaces logged the mismatch and returned it anyway."""
    engine.faces = [_face(seed=1, dim=EMBEDDING_DIM // 2)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "invalid_embedding"


@pytest.mark.parametrize("bad", [np.nan, np.inf, -np.inf], ids=["nan", "inf", "-inf"])
def test_a_non_finite_embedding_fails_the_job(
    bad: float, engine: StubEngine, settings: Config
) -> None:
    """Regression: the stage this replaces logged this and returned it anyway."""
    vector = _vector(seed=1)
    vector[0] = bad
    engine.faces = [DetectedFace(index=0, bbox=_BOX, embedding=vector)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "invalid_embedding"


def test_a_zero_embedding_fails_the_job(engine: StubEngine, settings: Config) -> None:
    """Cosine distance against a zero vector is undefined, so it is not a vector."""
    engine.faces = [DetectedFace(index=0, bbox=_BOX, embedding=np.zeros(EMBEDDING_DIM))]

    with pytest.raises(InvalidEmbeddingError):
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)


def test_an_embedding_that_stores_as_all_zeros_fails_the_job(
    engine: StubEngine, settings: Config
) -> None:
    """The check is on the stored value — float32 — not on the float64 that arrived.

    Every element here is non-zero as a float64 and zero as the float32 the
    ``vector(128)`` column holds, so a check made before the cast calls it a
    usable vector. Stored, it is an all-zero one: pgvector's cosine distance
    against it is NaN, and the matcher drops a NaN without a word, so every face
    would silently match nobody.
    """
    underflowing = np.full(EMBEDDING_DIM, 1e-50)  # float64, as an engine may hand it over
    # The premise, measured here rather than assumed.
    assert underflowing.any(), "every element must be non-zero before the cast"
    assert not underflowing.astype(np.float32).any(), "and all of them must underflow"

    engine.faces = [DetectedFace(index=0, bbox=_BOX, embedding=underflowing)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "invalid_embedding"


def test_an_embedding_whose_squares_underflow_fails_the_job(
    engine: StubEngine, settings: Config
) -> None:
    """A vector can survive the cast to float32 and still be one the index cannot answer for.

    Every element here is a non-zero float32, so a check of the stored *values*
    keeps it — and it is not a zero vector by that reading. But pgvector's cosine
    distance accumulates the squares in float32 too, and ``(1e-30) ** 2`` is below
    the smallest float32 there is: the sums come out zero and the distances stop
    being distances. Measured against the deployment's pgvector (0.8.7), this row
    sits 0 away from all forty dlib-shaped unit vectors it was queried with — a
    perfect match with every face — and NaN away from itself. The norm of the
    stored value is 0 exactly there and 1.1e-21 at 1e-22, where the distances come
    back right, so the norm is what tells the two apart.
    """
    degenerate = np.full(EMBEDDING_DIM, 1e-30)  # float64, as an engine may hand it over
    stored = degenerate.astype(np.float32)
    # The premise, measured here rather than assumed: this is a vector a check of
    # the stored values calls non-zero and the index cannot answer for.
    assert stored.any(), "every element must still be a non-zero float32"
    assert float(np.linalg.norm(stored)) == 0.0, "and the sum of their squares must vanish"

    engine.faces = [DetectedFace(index=0, bbox=_BOX, embedding=degenerate)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "invalid_embedding"


def test_an_embedding_that_is_not_a_vector_fails_the_job(
    engine: StubEngine, settings: Config
) -> None:
    """A caller bug still has to arrive as this stage's failure, not numpy's."""
    engine.faces = [
        DetectedFace(index=0, bbox=_BOX, embedding=cast("np.ndarray", "not a vector at all"))
    ]

    with pytest.raises(InvalidEmbeddingError):
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)


def test_one_face_without_a_usable_vector_fails_the_whole_job(
    engine: StubEngine, settings: Config
) -> None:
    """A bad vector is not a face to drop, and the good ones are not returned.

    Dropping it would leave a two-vector answer to a three-face photo, with the
    remaining vectors associated with positions that no longer agree with what
    the result reports. The job fails instead.
    """
    engine.faces = [
        _face(index=0, seed=1),
        _face(index=1, seed=2, dim=EMBEDDING_DIM // 2),
        _face(index=2, seed=3),
    ]

    with pytest.raises(InvalidEmbeddingError):
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)


def test_a_vector_supplied_as_a_plain_list_is_checked_by_value(
    engine: StubEngine, settings: Config
) -> None:
    """The boundary is the vector's values, not the object holding them.

    ``DetectedFace.embedding`` is declared as an array, and the engine returns
    one; this stage reads the numbers, so a vector that arrives as a plain list
    passes the same check and comes back as it arrived — the converted copy is
    the check's, not the answer's. Re-establishing the engine's type here would
    be machinery for an engine that has already broken its own declared
    contract, and that is not this stage's to repair.
    """
    vector = [float(value) for value in _vector(seed=1)]
    supplied = DetectedFace(index=0, bbox=_BOX, embedding=cast("np.ndarray", vector))
    engine.faces = [supplied]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert faces[0] is supplied
    assert faces[0].embedding is vector


def test_engine_and_settings_are_keyword_only() -> None:
    """Two values worth naming at every call site, and a name is what the caller reads."""
    parameters = inspect.signature(detect_faces).parameters

    assert parameters["image_bytes"].kind is inspect.Parameter.POSITIONAL_OR_KEYWORD
    assert parameters["engine"].kind is inspect.Parameter.KEYWORD_ONLY
    assert parameters["settings"].kind is inspect.Parameter.KEYWORD_ONLY


def test_an_inference_failure_propagates_as_the_engines_own_error(
    engine: StubEngine, settings: Config
) -> None:
    """An inference failure is the engine's to report, not this stage's to relabel.

    The stage neither swallows it nor wraps it in its own family: ``InferenceError``
    is what the consumer classifies, and the polarity it applies is the module's
    written-down decision. A failure part-way through a photo must also leave no
    partial result behind, so no vector can be attributed to another face.
    """
    engine.failure = InferenceError("dlib could not encode face 1 of 3")

    with pytest.raises(InferenceError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value is engine.failure
    assert not isinstance(caught.value, PipelineError)


# ── The decode ────────────────────────────────────────────────────────────────


@pytest.mark.parametrize(
    "data",
    [b"this is not an image", b"", b"\x89PNG truncated"],
    ids=["not-an-image", "empty", "truncated-png"],
)
def test_bytes_whose_size_cannot_be_established_are_refused(
    data: bytes, engine: StubEngine, settings: Config
) -> None:
    """No parser can bound these, so they are refused before a decoder sees them.

    Measured, not assumed: cv2 decodes none of them either — it raises for the
    empty buffer and answers ``None`` for the other two — but here the refusal
    happens before ``imdecode`` could have allocated a raster nothing had
    bounded, which is the ordering the cap exists to hold.
    """
    with pytest.raises(UnknownImageSizeError) as caught:
        detect_faces(data, engine=engine, settings=settings)

    assert caught.value.code == "unknown_image_size"
    assert caught.value.permanent is True
    assert engine.images == []


def test_a_format_pillow_cannot_identify_is_refused_before_the_decoder_runs(
    decode_spy: list[int], engine: StubEngine, settings: Config
) -> None:
    """The hole this refusal closes: a file cv2 decodes and nothing else can bound.

    Radiance HDR is the measured case — ``cv2.imdecode`` turns it into a full
    raster and ``PIL.Image.open`` cannot identify it. Passing it down to the
    decoder is what would make the pixel cap answer only *after* the bitmap
    existed, which is the one thing the ordering is for.
    """
    data = _hdr_bytes(_rgb())
    assert cv2.imdecode(np.frombuffer(data, np.uint8), cv2.IMREAD_COLOR) is not None
    decode_spy.clear()

    with pytest.raises(UnknownImageSizeError) as caught:
        detect_faces(data, engine=engine, settings=settings)

    assert caught.value.code == "unknown_image_size"
    assert decode_spy == []
    assert engine.images == []


def test_a_body_the_decoder_cannot_read_is_an_invalid_image(
    engine: StubEngine, settings: Config
) -> None:
    """The size was established — the data does not decode, which is its own failure.

    A truncated PNG whose header parses is what separates this from the refusal
    above: the cap answered, so the file is refused for what it holds rather
    than for what could not be measured.
    """
    with pytest.raises(InvalidImageError) as caught:
        detect_faces(_half_png_bytes(), engine=engine, settings=settings)

    assert caught.value.code == "invalid_image"
    assert caught.value.permanent is True
    assert engine.images == []


def test_a_file_the_header_parser_finds_broken_is_an_invalid_image(
    engine: StubEngine, settings: Config
) -> None:
    """Pillow's refusal to parse a cut file is this stage's "not an image", not its
    "size unknown" one: the parser identified the format and found the file
    broken, which is evidence about the bytes.

    Regression guard for the clause itself: with ``OSError`` uncought this
    escapes as a bare ``builtins.OSError`` — a failure with no code, permanent
    flag or place in the taxonomy the consumer classifies by.
    """
    with pytest.raises(InvalidImageError) as caught:
        detect_faces(_half_jpeg_bytes(), engine=engine, settings=settings)

    assert caught.value.code == "invalid_image"
    assert caught.value.permanent is True
    assert engine.images == []


def test_a_decoder_that_runs_out_of_memory_is_retryable(
    monkeypatch: pytest.MonkeyPatch, engine: StubEngine, settings: Config
) -> None:
    """An allocation failure is transient here, unlike every other decode failure.

    The photo is not the problem — the worker's memory is — so the message is
    left for redelivery rather than deleted, and a retry that cannot succeed
    ends up in the DLQ where a person sees it.
    """
    monkeypatch.setattr(cv2, "imdecode", _out_of_memory_decoder)

    with pytest.raises(DecoderOutOfMemoryError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "decoder_out_of_memory"
    assert caught.value.permanent is False
    # The chain says where the polarity came from: the shared decode classified
    # cv2's status, and this layer is what turned it transient.
    cause = caught.value.__cause__
    assert isinstance(cause, DecoderOutOfMemory)
    assert isinstance(cause.__cause__, cv2.error)
    assert cause.__cause__.code == cv2.Error.StsNoMem
    assert engine.images == []


def test_a_decompression_bomb_header_is_refused_as_too_many_pixels(
    monkeypatch: pytest.MonkeyPatch, engine: StubEngine, settings: Config
) -> None:
    """Pillow's own bomb refusal is this stage's too-many-pixels failure, not its
    "unknown size" one: the file has a size, and that size is the problem."""
    monkeypatch.setattr(Image, "MAX_IMAGE_PIXELS", 4)  # the 16x16 fixture is 256 pixels

    with pytest.raises(ImageTooManyPixelsError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "image_too_many_pixels"
    assert engine.images == []


def test_an_image_over_the_pixel_cap_is_refused(engine: StubEngine) -> None:
    """The byte cap bounds the file; this bounds what the file expands to."""
    settings = config.model_copy(update={"max_image_pixels": 100})

    with pytest.raises(ImageTooManyPixelsError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "image_too_many_pixels"
    assert caught.value.permanent is True
    assert engine.images == []


def test_an_image_at_the_pixel_cap_is_not_refused(engine: StubEngine) -> None:
    """The cap is a bound, not a threshold: exactly at it is allowed through.

    Both sides are asserted because a ``>=`` slip would refuse a photo at
    exactly the configured size, and only the at-the-cap half notices.
    """
    data = _png_bytes(_rgb())  # 16 x 16 = 256 pixels
    engine.faces = [_face(seed=1)]

    at_the_cap = config.model_copy(update={"max_image_pixels": 256})
    assert len(detect_faces(data, engine=engine, settings=at_the_cap)) == 1

    one_pixel_over = config.model_copy(update={"max_image_pixels": 255})
    with pytest.raises(ImageTooManyPixelsError):
        detect_faces(data, engine=engine, settings=one_pixel_over)


def test_an_oversize_header_is_refused_before_the_decoder_runs(
    decode_spy: list[int], engine: StubEngine
) -> None:
    """The cap is applied to the declared size, before a decoder allocates a raster.

    A few-hundred-KB file can declare a raster of gigabytes, so the refusal has
    to happen on the header — which is what ``PIL.Image.open`` answers without
    building the bitmap. Decoding is spied on to make that ordering observable:
    "``imdecode`` never ran" is what "no raster was allocated" means here.
    """
    settings = config.model_copy(update={"max_image_pixels": 100})

    with pytest.raises(ImageTooManyPixelsError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "image_too_many_pixels"
    assert decode_spy == []
    assert engine.images == []


def test_the_decoded_size_is_checked_again_after_the_decode(
    monkeypatch: pytest.MonkeyPatch, engine: StubEngine
) -> None:
    """The header is attacker-controlled; the decoder's answer is not.

    A header that declares 16x16 while the decoder produces a larger raster is
    exactly what the second check is for, so the decoder is replaced with one
    that does that.
    """
    monkeypatch.setattr(
        cv2, "imdecode", lambda *args, **kwargs: np.zeros((400, 400, 3), dtype=np.uint8)
    )
    settings = config.model_copy(update={"max_image_pixels": 100_000})  # decoded: 160_000

    with pytest.raises(ImageTooManyPixelsError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert caught.value.code == "image_too_many_pixels"
    assert engine.images == []


def test_the_engine_receives_the_decoded_image_as_rgb(engine: StubEngine, settings: Config) -> None:
    """The engine takes RGB and does not convert, so the decode site does.

    The bytes are a PNG, which cv2 decodes to BGR, and a blue-dominant and a
    red-dominant reading of the same pixels are the difference a channel swap
    makes. The assertion is therefore on the channel order the engine was
    handed, not on the conversion having been called.
    """
    image = _rgb(red=200, green=20, blue=30)

    detect_faces(_png_bytes(image), engine=engine, settings=settings)

    assert len(engine.images) == 1
    received = engine.images[0]
    assert np.array_equal(received, image)
    assert not np.array_equal(received, cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert received[0, 0].tolist() == [200, 20, 30]


# The four-channel case — an alpha PNG must still arrive as HxWx3 — is asserted
# where the shape is fixed now: ``tests/unit/imaging/test_decode.py``.

# ── Nothing persisted, nothing held ───────────────────────────────────────────


def test_nothing_is_written_to_disk_when_the_stage_succeeds(
    engine: StubEngine, settings: Config, disk_writes: list[str]
) -> None:
    engine.faces = [_face(index=0, seed=1), _face(index=1, seed=2)]

    detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert disk_writes == []


def test_nothing_is_written_to_disk_when_the_stage_fails(
    engine: StubEngine, settings: Config, disk_writes: list[str]
) -> None:
    engine.faces = [_face(seed=1, dim=EMBEDDING_DIM // 2)]

    with pytest.raises(InvalidEmbeddingError):
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    assert disk_writes == []


def test_the_returned_faces_carry_no_pixels(engine: StubEngine, settings: Config) -> None:
    """The answer is a box and a vector per face — never a crop, never the raster.

    Nothing reachable from the result holds the decoded image, which is what the
    reference checks once the stub's own record is dropped. It does not pin the
    *release* — a frame that returned is destroyed anyway, and the raise path
    below is the one that binds — it pins what the answer is made of.
    """
    engine.faces = [_face(seed=1)]

    faces = detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    reference = weakref.ref(engine.images[0])
    engine.images.clear()  # the stub's own record, not the stage's
    gc.collect()

    assert reference() is None
    assert faces[0].embedding.shape == (EMBEDDING_DIM,)
    assert faces[0].bbox == _BOX


def test_the_raster_is_released_when_the_stage_raises(engine: StubEngine, settings: Config) -> None:
    """The traceback keeps this stage's frame alive, so the frame must not hold the raster.

    Whoever classifies the failure keeps the exception, and an exception keeps
    every frame it unwound through — including the one that held the decoded
    bitmap. The name is unbound before the raise, so a failed job does not pin a
    raster as large as the pixel cap.
    """
    engine.faces = [_face(seed=1, dim=EMBEDDING_DIM // 2)]

    with pytest.raises(InvalidEmbeddingError) as caught:
        detect_faces(_png_bytes(_rgb()), engine=engine, settings=settings)

    reference = weakref.ref(engine.images[0])
    engine.images.clear()
    gc.collect()

    frames = [frame.f_code.co_name for frame, _ in traceback.walk_tb(caught.value.__traceback__)]
    assert "detect_faces" in frames  # the frame being measured is really in the traceback
    assert reference() is None
