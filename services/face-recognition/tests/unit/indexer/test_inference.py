"""Unit tests for the inference boundary in ``indexer/inference``.

``face_recognition`` is replaced in ``sys.modules`` before the engine imports it,
so nothing here needs a dlib build or a photograph: the stub decides what the
library returns, which is the only way to reach the failure paths — a vector of
the wrong size, a non-finite one, a library that raises mid-call.

That the failures raise at all is the point of most of these tests. The engine
this replaces logged a wrong or non-finite vector and returned it anyway, and let
an encoding exception escape as ``UnboundLocalError``, so a bad vector reached
the index and read downstream as "no match".

The names here are a contract: the signup path, the pipeline and the readiness
endpoint are written against ``InferenceEngine``, ``DetectedFace`` and
``InferenceError``.
"""

from __future__ import annotations

import subprocess
import sys
from dataclasses import FrozenInstanceError
from pathlib import Path
from types import SimpleNamespace
from typing import Any, Literal
from unittest.mock import MagicMock

import numpy as np
import pytest

from indexer.inference import DetectedFace, InferenceEngine, InferenceError

pytestmark = pytest.mark.unit

_DIM = 128
_BOX = (10, 90, 80, 20)  # dlib's order: top, right, bottom, left
_OTHER_BOX = (100, 190, 180, 120)
_SERVICE_ROOT = Path(__file__).parents[3]

# dlib's CNN detector, measured against the installed library: it raises on any
# image under 3 rows or 4 columns — "Filter windows must be small enough to fit
# into the padded image" below that, and a tensor-size assertion at 3x3 — so 4x4
# is the smallest square it accepts, while HOG answers [] at any size at all.
# The stub below enforces this, because a mock that answers every array with the
# same [] is exactly what let a 1x1 startup probe pass this suite while the real
# service died on every start.
_CNN_MIN_ROWS = 3
_CNN_MIN_COLS = 4


def _image(*, blue: int = 10, green: int = 50, red: int = 200) -> np.ndarray:
    """A solid ``HxWx3`` array — RGB, the engine's only accepted colour order."""
    image = np.zeros((120, 100, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = blue, green, red
    return image


def _vector(*, seed: int = 0, dim: int = _DIM) -> np.ndarray:
    """A raw vector shaped like dlib's output: float64, unnormalised."""
    return np.random.RandomState(seed).randn(dim).astype(np.float64)


def _normalised(vector: np.ndarray) -> np.ndarray:
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _arrange(fr: SimpleNamespace, *, locations=(), encodings=()) -> None:
    fr.face_locations.return_value = list(locations)
    fr.face_encodings.return_value = list(encodings)


class _CnnAwareFaceLocations(MagicMock):
    """A ``face_locations`` stub that keeps dlib's real CNN size floor.

    Everything here is the mock's own — ``return_value``, ``side_effect``,
    ``call_args`` and ``reset_mock`` behave as they do on any ``MagicMock`` —
    except the one constraint this service was actually broken by: dlib's CNN
    detector raises on an image below :data:`_CNN_MIN_ROWS` rows or
    :data:`_CNN_MIN_COLS` columns. With it, a startup probe the real library
    would refuse cannot pass here either, which is the hole a bare ``MagicMock``
    left: it answered the 1x1 probe with ``[]`` because it answers anything.

    The real library is exercised in ``tests/smoke/test_smoke_inference.py``;
    this is the fast guard that fails when the probe image shrinks back below
    what the configured detector accepts.
    """

    def __call__(self, image: np.ndarray, *args: Any, **kwargs: Any) -> Any:
        rows, cols = image.shape[0], image.shape[1]
        if kwargs.get("model") == "cnn" and (rows < _CNN_MIN_ROWS or cols < _CNN_MIN_COLS):
            raise RuntimeError("Filter windows must be small enough to fit into the padded image.")
        return super().__call__(image, *args, **kwargs)


@pytest.fixture
def fr(monkeypatch: pytest.MonkeyPatch) -> SimpleNamespace:
    """A stubbed ``face_recognition`` module, in place before the engine imports it.

    The detector is not a bare ``MagicMock``: it carries dlib's real CNN size
    floor, so a probe image the real library would raise on fails here too.
    """
    stub = SimpleNamespace(
        face_locations=_CnnAwareFaceLocations(return_value=[]),
        face_encodings=MagicMock(return_value=[]),
    )
    monkeypatch.setitem(sys.modules, "face_recognition", stub)
    return stub


@pytest.fixture
def engine(fr: SimpleNamespace) -> InferenceEngine:
    """An initialised engine, with the warm-up's library calls cleared."""
    instance = InferenceEngine()
    instance.initialize()
    fr.face_locations.reset_mock()
    fr.face_encodings.reset_mock()
    return instance


# ── DetectedFace ──────────────────────────────────────────────────────────────


def test_detected_face_carries_its_index_box_and_embedding() -> None:
    embedding = _vector()
    face = DetectedFace(index=2, bbox=_BOX, embedding=embedding)

    assert face.index == 2
    assert face.bbox == _BOX
    assert face.embedding is embedding


def test_detected_face_cannot_be_mutated() -> None:
    face = DetectedFace(index=0, bbox=_BOX, embedding=_vector())

    with pytest.raises(FrozenInstanceError):
        face.index = 1  # ty: ignore[invalid-assignment]


def test_detected_faces_compare_without_comparing_the_embedding() -> None:
    """Two faces are the same face when they are the same face in the photo.

    Regression: with the generated equality, comparing values whose arrays differ
    raised "truth value of an array is ambiguous" instead of answering.
    """
    same_face = DetectedFace(index=0, bbox=_BOX, embedding=_vector(seed=1))
    different_embedding = DetectedFace(index=0, bbox=_BOX, embedding=_vector(seed=2))
    other_face = DetectedFace(index=1, bbox=_BOX, embedding=_vector(seed=1))

    assert same_face == different_embedding
    assert same_face != other_face


def test_detected_faces_compare_against_equal_vectors_field_by_field() -> None:
    vector = _vector()
    left = DetectedFace(index=0, bbox=_BOX, embedding=vector)
    right = DetectedFace(index=0, bbox=_BOX, embedding=vector.copy())

    assert left == right
    assert np.array_equal(left.embedding, right.embedding)


def test_importing_the_module_does_not_load_the_model() -> None:
    """dlib is imported by ``initialize``, so an import stays cheap and side-effect free."""
    code = "import sys, indexer.inference; print('face_recognition' in sys.modules)"
    result = subprocess.run(
        [sys.executable, "-c", code],
        capture_output=True,
        text=True,
        cwd=_SERVICE_ROOT,
        check=True,
    )

    assert result.stdout.strip() == "False"


# ── initialize ────────────────────────────────────────────────────────────────


def test_the_engine_starts_uninitialised(fr: SimpleNamespace) -> None:
    assert InferenceEngine().is_initialized is False


def test_initialize_loads_the_model_and_reports_it(fr: SimpleNamespace) -> None:
    instance = InferenceEngine()
    instance.initialize()

    assert instance.is_initialized is True


def test_initialize_warms_the_model(fr: SimpleNamespace) -> None:
    """One detection runs at startup, so a model that loads but cannot run fails now."""
    InferenceEngine().initialize()

    assert fr.face_locations.call_count == 1


def test_initialize_is_idempotent(fr: SimpleNamespace) -> None:
    instance = InferenceEngine()
    instance.initialize()
    instance.initialize()

    assert instance.is_initialized is True
    assert fr.face_locations.call_count == 1


def test_constructing_the_engine_touches_the_model_not_at_all(fr: SimpleNamespace) -> None:
    InferenceEngine()

    assert fr.face_locations.call_count == 0
    assert fr.face_encodings.call_count == 0


def test_initialize_raises_when_the_library_is_missing(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setitem(sys.modules, "face_recognition", None)  # importing this raises

    with pytest.raises(InferenceError, match="startup probe"):
        InferenceEngine().initialize()


def test_initialize_raises_when_the_model_cannot_run(fr: SimpleNamespace) -> None:
    fr.face_locations.side_effect = RuntimeError("dlib is broken")

    with pytest.raises(InferenceError, match="startup probe"):
        InferenceEngine().initialize()


@pytest.mark.parametrize("detector", ["hog", "cnn"])
def test_initialize_probes_through_the_configured_detector(
    fr: SimpleNamespace, detector: Literal["hog", "cnn"]
) -> None:
    """The startup probe runs the detector the service is configured with.

    Quietly probing with HOG for a CNN-configured engine would prove the wrong
    model executes: a CNN that cannot run would pass startup and fail on the
    first photo a job sends, which is the failure the probe exists to move
    forward to startup.
    """
    InferenceEngine(detection_model=detector).initialize()

    assert fr.face_locations.call_args.kwargs["model"] == detector


def test_initialize_probes_with_an_image_the_cnn_detector_accepts(fr: SimpleNamespace) -> None:
    """Regression: the probe was a 1x1 image, which dlib's CNN detector raises on.

    HOG answers ``[]`` for a 1x1 array — and so did the bare mock this suite
    used, because it answers anything — so nothing here noticed. With
    ``FACE_DETECTION_MODEL=cnn``, a value ``Config`` declares legal and
    ``.env.example`` documents, the real library raised inside the lifespan:
    uvicorn exited 1, the worker returned 1, and the service served nothing on
    every start. The stub's CNN floor is what makes that reproducible without
    the weights.
    """
    instance = InferenceEngine(detection_model="cnn")
    instance.initialize()

    assert instance.is_initialized is True
    probe = fr.face_locations.call_args.args[0]
    assert probe.shape[0] >= _CNN_MIN_ROWS, f"the CNN probe is {probe.shape[0]} rows"
    assert probe.shape[1] >= _CNN_MIN_COLS, f"the CNN probe is {probe.shape[1]} columns"


def test_a_failed_initialize_leaves_the_engine_unusable(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setitem(sys.modules, "face_recognition", None)
    instance = InferenceEngine()

    with pytest.raises(InferenceError):
        instance.initialize()

    assert instance.is_initialized is False
    with pytest.raises(InferenceError, match="not initialized"):
        instance.detect(_image())


# ── detect ────────────────────────────────────────────────────────────────────


def test_detect_before_initialize_raises(fr: SimpleNamespace) -> None:
    with pytest.raises(InferenceError, match="not initialized"):
        InferenceEngine().detect(_image())


def test_detect_returns_nothing_when_there_is_no_face(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    """Zero faces is a valid outcome — no match, not a failure."""
    _arrange(fr, locations=[])

    assert engine.detect(_image()) == []
    fr.face_encodings.assert_not_called()


def test_detect_returns_one_face_per_detection(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(
        fr,
        locations=[_BOX, _OTHER_BOX, (200, 260, 280, 210)],
        encodings=[_vector(seed=1), _vector(seed=2), _vector(seed=3)],
    )

    faces = engine.detect(_image())

    assert [face.index for face in faces] == [0, 1, 2]
    assert [face.bbox for face in faces] == [_BOX, _OTHER_BOX, (200, 260, 280, 210)]


def test_detect_keeps_each_embedding_with_its_own_face(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    first, second = _vector(seed=1), _vector(seed=2)
    _arrange(fr, locations=[_BOX, _OTHER_BOX], encodings=[first, second])

    faces = engine.detect(_image())

    assert np.allclose(faces[0].embedding, _normalised(first), atol=1e-6)
    assert np.allclose(faces[1].embedding, _normalised(second), atol=1e-6)
    assert not np.allclose(faces[0].embedding, faces[1].embedding)


def test_detect_returns_normalised_float32_embeddings(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, locations=[_BOX], encodings=[_vector() * 1000])  # far from unit length

    embedding = engine.detect(_image())[0].embedding

    assert embedding.shape == (_DIM,)
    assert embedding.dtype == np.float32
    assert abs(float(np.linalg.norm(embedding)) - 1.0) < 1e-5


def test_detect_raises_on_a_wrong_dimension_embedding(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    """Regression: the old engine logged the mismatch and returned the vector anyway."""
    _arrange(fr, locations=[_BOX], encodings=[_vector(dim=512)])

    with pytest.raises(InferenceError, match="128-D"):
        engine.detect(_image())


@pytest.mark.parametrize("bad", [np.nan, np.inf, -np.inf], ids=["nan", "inf", "-inf"])
def test_detect_raises_on_a_non_finite_embedding(
    engine: InferenceEngine, fr: SimpleNamespace, bad: float
) -> None:
    """Regression: the old engine logged this and returned the vector anyway."""
    vector = _vector()
    vector[0] = bad
    _arrange(fr, locations=[_BOX], encodings=[vector])

    with pytest.raises(InferenceError, match="non-finite"):
        engine.detect(_image())


def test_detect_raises_on_a_zero_embedding(engine: InferenceEngine, fr: SimpleNamespace) -> None:
    """Cosine distance against a zero vector is undefined, so it is not a vector."""
    _arrange(fr, locations=[_BOX], encodings=[np.zeros(_DIM)])

    with pytest.raises(InferenceError, match="zero-norm"):
        engine.detect(_image())


def test_detect_raises_when_the_detector_fails(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    fr.face_locations.side_effect = RuntimeError("dlib exploded")

    with pytest.raises(InferenceError, match="detection failed"):
        engine.detect(_image())


def test_detect_raises_when_the_encoder_fails(engine: InferenceEngine, fr: SimpleNamespace) -> None:
    """Regression: this used to escape as ``UnboundLocalError`` — ``encodings`` was
    bound inside the ``try`` and read after the ``except``."""
    _arrange(fr, locations=[_BOX])
    fr.face_encodings.side_effect = RuntimeError("dlib exploded")

    with pytest.raises(InferenceError, match="encoding failed"):
        engine.detect(_image())


def test_detect_raises_when_a_face_has_no_embedding(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    """Two boxes, one vector: the second face must not inherit the first's embedding."""
    _arrange(fr, locations=[_BOX, _OTHER_BOX], encodings=[_vector()])

    with pytest.raises(InferenceError, match="2 faces but the encoder produced 1"):
        engine.detect(_image())


def test_detect_rejects_an_image_that_is_not_hxwxc(engine: InferenceEngine) -> None:
    with pytest.raises(InferenceError, match="HxWx3"):
        engine.detect(np.zeros((120, 100), dtype=np.uint8))


@pytest.mark.parametrize(
    "not_an_image",
    [None, 7, "an image", [[1, 2, 3]], [[1, 2], [3]]],
    ids=["none", "int", "str", "one_row", "ragged"],
)
def test_detect_raises_on_something_that_is_not_an_image(
    engine: InferenceEngine, not_an_image: object
) -> None:
    """A caller bug still has to arrive as ``InferenceError``, not ``AttributeError``."""
    with pytest.raises(InferenceError):
        engine.detect(not_an_image)  # ty: ignore[invalid-argument-type]


@pytest.mark.parametrize(
    ("blue", "red"),
    [(200, 10), (10, 200)],  # blue-dominant, red-dominant
    ids=["blue_dominant", "red_dominant"],
)
def test_detect_never_reorders_the_channels(
    engine: InferenceEngine, fr: SimpleNamespace, blue: int, red: int
) -> None:
    """No colour guess: whatever order arrives is the order the model sees.

    The heuristic this replaced swapped channels for blue-dominant content only,
    so a red-dominant BGR photo — the common portrait case — reached the model
    with red and blue exchanged, changing both the detection and the embedding.
    """
    _arrange(fr, locations=[])
    image = _image(blue=blue, green=50, red=red)

    engine.detect(image)

    passed = fr.face_locations.call_args[0][0]
    assert passed is image
    assert [int(passed[:, :, channel].mean()) for channel in range(3)] == [blue, 50, red]


def test_detect_uses_the_configured_detector(fr: SimpleNamespace) -> None:
    instance = InferenceEngine(detection_model="cnn")
    instance.initialize()
    _arrange(fr, locations=[])
    fr.face_locations.reset_mock()

    instance.detect(_image())

    assert fr.face_locations.call_args.kwargs["model"] == "cnn"


def test_detect_uses_the_configured_jitter_count(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, locations=[_BOX], encodings=[_vector()])

    engine.detect(_image())

    assert fr.face_encodings.call_args.kwargs["num_jitters"] == 1


def test_detect_uses_a_custom_embedding_dimension(fr: SimpleNamespace) -> None:
    instance = InferenceEngine(embedding_dim=512)
    instance.initialize()
    _arrange(fr, locations=[_BOX], encodings=[_vector(dim=512)])

    assert instance.detect(_image())[0].embedding.shape == (512,)


def test_failure_messages_never_carry_the_embedding(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    """Embeddings must not leak into logs or error messages."""
    _arrange(fr, locations=[_BOX], encodings=[np.full(512, 12345.0)])

    with pytest.raises(InferenceError) as excinfo:
        engine.detect(_image())

    assert "12345" not in str(excinfo.value)
    assert "(512,)" in str(excinfo.value)  # the shape is named, the values are not


# ── embed ─────────────────────────────────────────────────────────────────────


def test_embed_before_initialize_raises(fr: SimpleNamespace) -> None:
    with pytest.raises(InferenceError, match="not initialized"):
        InferenceEngine().embed(_image(), _BOX)


def test_embed_returns_a_normalised_float32_vector(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, encodings=[_vector() * 1000])

    embedding = engine.embed(_image(), _BOX)

    assert embedding.shape == (_DIM,)
    assert embedding.dtype == np.float32
    assert abs(float(np.linalg.norm(embedding)) - 1.0) < 1e-5


def test_embed_asks_the_library_for_exactly_the_given_box(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, encodings=[_vector()])
    image = _image()

    engine.embed(image, _BOX)

    assert fr.face_encodings.call_args.kwargs["known_face_locations"] == [_BOX]
    assert fr.face_encodings.call_args[0][0] is image  # RGB in, RGB out, no reorder
    assert fr.face_locations.call_count == 0  # a box is given, so nothing is searched for


def test_embed_raises_on_a_wrong_dimension_embedding(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, encodings=[_vector(dim=512)])

    with pytest.raises(InferenceError, match="128-D"):
        engine.embed(_image(), _BOX)


def test_embed_raises_on_a_non_finite_embedding(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    vector = _vector()
    vector[-1] = np.nan
    _arrange(fr, encodings=[vector])

    with pytest.raises(InferenceError, match="non-finite"):
        engine.embed(_image(), _BOX)


def test_embed_raises_on_a_zero_embedding(engine: InferenceEngine, fr: SimpleNamespace) -> None:
    """Cosine distance against a zero vector is undefined, so it cannot be stored."""
    _arrange(fr, encodings=[np.zeros(_DIM)])

    with pytest.raises(InferenceError, match="zero-norm"):
        engine.embed(_image(), _BOX)


def test_embed_raises_on_something_that_is_not_an_image(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, encodings=[_vector()])

    with pytest.raises(InferenceError, match="HxWx3"):
        engine.embed([1, 2, 3], _BOX)  # ty: ignore[invalid-argument-type]


def test_embed_raises_when_the_encoder_produces_nothing(
    engine: InferenceEngine, fr: SimpleNamespace
) -> None:
    _arrange(fr, encodings=[])

    with pytest.raises(InferenceError, match="expected one embedding"):
        engine.embed(_image(), _BOX)


def test_embed_raises_when_the_encoder_fails(engine: InferenceEngine, fr: SimpleNamespace) -> None:
    fr.face_encodings.side_effect = RuntimeError("dlib exploded")

    with pytest.raises(InferenceError, match="encoding failed"):
        engine.embed(_image(), _BOX)
