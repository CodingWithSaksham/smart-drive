"""Smoke test: the real dlib engine, run against the committed face fixture.

Every other module in this suite substitutes a stand-in for ``face_recognition``.
This one does not: it loads dlib's HOG detector and ResNet encoder and runs them
over ``tests/data/sample_face.jpg``, which is the only way to notice that the
model — or the photograph it is pointed at — has stopped working. It also
initializes the engine for the CNN detector, which is a property of the real
dlib build and cannot be stood in for.

The fixture itself is therefore under test here as much as the engine is. The
file arrived once as an HTML error page saved under a ``.jpg`` name, and nothing
noticed, because nothing ever decoded it. The guard below is what makes that
failure loud.

Marked ``smoke`` so CI can run it as its own group and the ordinary unit run can
skip it: it needs the model weights, but no service.
"""

from __future__ import annotations

from pathlib import Path
from typing import Literal

import cv2
import numpy as np
import pytest

from indexer.inference import EMBEDDING_DIM, InferenceEngine

pytestmark = pytest.mark.smoke

FIXTURE = Path(__file__).parent.parent / "data" / "sample_face.jpg"


@pytest.fixture(scope="module")
def engine() -> InferenceEngine:
    """The real engine, initialized once: loading dlib's weights is the slow part.

    Module-scoped, and the weights are loaded when ``face_recognition`` is first
    imported — which the process does once however many modules ask for an
    engine, so a second module's copy of this fixture costs the 32x32 startup
    probe and nothing else (measured: 0.0000 s against 0.82 s for the first).
    Hoisting it to a session-scoped fixture shared across modules therefore buys
    nothing measurable, and is not done.
    """
    engine = InferenceEngine()
    engine.initialize()
    return engine


@pytest.fixture(scope="module")
def image() -> np.ndarray:
    """The fixture decoded to RGB, the only colour order the engine accepts.

    A file that will not decode fails here rather than at the detector, so a
    fixture that is not an image at all is reported as exactly that.
    """
    bgr = cv2.imdecode(np.frombuffer(FIXTURE.read_bytes(), dtype=np.uint8), cv2.IMREAD_COLOR)
    if bgr is None or bgr.size == 0:
        pytest.fail(
            f"{FIXTURE} is not a decodable image ({FIXTURE.stat().st_size} bytes). "
            f"Run `file {FIXTURE}`: a saved error page or an LFS pointer reads as "
            "text here, and this smoke test cannot mean anything until it is replaced "
            "with a real photograph."
        )
    return cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)


def test_fixture_is_a_decodable_single_face_image(engine: InferenceEngine, image) -> None:
    """Fixture-integrity guard: an image, holding exactly one face.

    Both halves are required. An undecodable file is caught by the ``image``
    fixture; a decodable one holding no face, or several, would make the
    embedding assertions below pass or fail for reasons that have nothing to do
    with the engine.
    """
    assert image.ndim == 3
    assert image.shape[2] == 3
    assert image.shape[0] > 0
    assert image.shape[1] > 0

    faces = engine.detect(image)
    assert len(faces) == 1, (
        f"expected exactly one face in {FIXTURE.name}, found {len(faces)}; the fixture "
        "must be a single front-facing portrait for this smoke test to mean anything"
    )


def test_embedding_is_128d_float32_and_unit_norm(engine: InferenceEngine, image) -> None:
    """What the index stores: a 128-D ``float32`` vector of unit length."""
    faces = engine.detect(image)
    assert len(faces) == 1, f"expected one face, found {len(faces)}"

    embedding = faces[0].embedding
    assert embedding.shape == (EMBEDDING_DIM,)
    assert embedding.dtype == np.float32
    assert np.isfinite(embedding).all()
    assert np.linalg.norm(embedding) == pytest.approx(1.0, abs=1e-5)


@pytest.mark.parametrize("detector", ["hog", "cnn"])
def test_initialize_succeeds_for_either_detector(detector: Literal["hog", "cnn"]) -> None:
    """``initialize()`` starts the real engine for every detector ``Config`` allows.

    Regression: the startup probe was a 1x1 image. The HOG detector answers
    ``[]`` for one — and the unit suite's mock answered it too — while the CNN
    detector raises, so ``FACE_DETECTION_MODEL=cnn``, a value ``Config``'s
    ``Literal`` declares legal and ``docs/model-upgrade.md`` recommends, took
    every start down: the lifespan aborted, uvicorn exited 1, the worker
    returned 1, and nothing was ever served. Which images the CNN accepts is a
    property of the real dlib build, so only a smoke test can check it; the unit
    suite pins the probe's size against the same floor without the weights.

    Measured here: initializing either engine is ~1.3 s, nearly all of it dlib
    importing and loading the weights.
    """
    engine = InferenceEngine(detection_model=detector)
    engine.initialize()

    assert engine.is_initialized is True
