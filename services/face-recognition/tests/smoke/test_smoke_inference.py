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


# ── A photograph that holds part of a face ────────────────────────────────────


@pytest.fixture(scope="module")
def hog_engine() -> InferenceEngine:
    """The HOG detector, named rather than inherited.

    The counts below are HOG's counts. The ``engine`` fixture above is whatever
    ``InferenceEngine`` defaults to — HOG today, but a default is a choice
    somebody else made, and this module also stands the CNN detector up. Asking
    for HOG explicitly is what makes the numbers mean what their docstring says:
    if the default moves to CNN, this test keeps measuring the detector it
    describes instead of silently re-pointing at another one and failing on the
    counts. Weights are loaded once per process, so a second engine here costs
    the startup probe and nothing else.
    """
    engine = InferenceEngine(detection_model="hog")
    engine.initialize()
    return engine


# A crop window of ``size`` of the frame, and where its top-left corner is put:
# ``(anchor_x, anchor_y)`` interpolates between flush-top-left (0) and
# flush-bottom-right (1), so every window lands inside the frame and the eight
# corners plus the centre are the nine placements. The last column is how many
# faces the HOG detector finds, and it is measured.
#
# The face is 107x107 at (235, 104) in the 500x625 frame, which is what these
# numbers are about:
#
#   * A quarter — 125x156 px — is smaller than the face plus the margin the
#     detector wants around it, so no placement reaches it. Nine zeroes.
#   * A half — 250x312 px — reaches the face only from the top edge, and only
#     when the window is pushed right: flush-left cuts the face at x=250 and
#     keeps a seventh of it, while the centre and right placements keep it
#     whole from x=235 or x=250. The middle and bottom rows start below the
#     face and find nothing.
#   * Three quarters — 375x469 px — holds the face from the top two rows
#     anywhere across the width; the bottom row starts at y=156, which is
#     below the face's midpoint, and the half it keeps is not enough.
#
# A different photograph moves every one of these. What does not move is that
# each is a list of faces rather than a failure.
_FACE_CROP_GRID = [
    ("quarter at top-left", 0.25, (0.0, 0.0), 0),
    ("quarter at top-centre", 0.25, (0.5, 0.0), 0),
    ("quarter at top-right", 0.25, (1.0, 0.0), 0),
    ("quarter at middle-left", 0.25, (0.0, 0.5), 0),
    ("quarter at centre", 0.25, (0.5, 0.5), 0),
    ("quarter at middle-right", 0.25, (1.0, 0.5), 0),
    ("quarter at bottom-left", 0.25, (0.0, 1.0), 0),
    ("quarter at bottom-centre", 0.25, (0.5, 1.0), 0),
    ("quarter at bottom-right", 0.25, (1.0, 1.0), 0),
    ("half at top-left", 0.5, (0.0, 0.0), 0),
    ("half at top-centre", 0.5, (0.5, 0.0), 1),
    ("half at top-right", 0.5, (1.0, 0.0), 1),
    ("half at middle-left", 0.5, (0.0, 0.5), 0),
    ("half at centre", 0.5, (0.5, 0.5), 0),
    ("half at middle-right", 0.5, (1.0, 0.5), 0),
    ("half at bottom-left", 0.5, (0.0, 1.0), 0),
    ("half at bottom-centre", 0.5, (0.5, 1.0), 0),
    ("half at bottom-right", 0.5, (1.0, 1.0), 0),
    ("three-quarters at top-left", 0.75, (0.0, 0.0), 1),
    ("three-quarters at top-centre", 0.75, (0.5, 0.0), 1),
    ("three-quarters at top-right", 0.75, (1.0, 0.0), 1),
    ("three-quarters at middle-left", 0.75, (0.0, 0.5), 1),
    ("three-quarters at centre", 0.75, (0.5, 0.5), 1),
    ("three-quarters at middle-right", 0.75, (1.0, 0.5), 1),
    ("three-quarters at bottom-left", 0.75, (0.0, 1.0), 0),
    ("three-quarters at bottom-centre", 0.75, (0.5, 1.0), 0),
    ("three-quarters at bottom-right", 0.75, (1.0, 1.0), 0),
]


@pytest.mark.parametrize(
    ("crop", "size", "anchor", "expected"),
    _FACE_CROP_GRID,
    ids=[row[0] for row in _FACE_CROP_GRID],
)
def test_a_crop_holding_part_of_a_face_is_faces_or_is_nobody_never_an_error(
    hog_engine: InferenceEngine,
    image: np.ndarray,
    crop: str,
    size: float,
    anchor: tuple[float, float],
    expected: int,
) -> None:
    """The engine answers a partial face with a list; which list is the detector's business.

    **The load-bearing half is that there is no third outcome.** A photograph
    that keeps only part of a face is one somebody uploaded, and it must leave
    this stage the way any other photograph does — as faces, or as none — so
    that a job completes with the matches it can justify. ``pipeline`` already
    treats zero faces as a valid outcome, so a crop the detector cannot use
    becomes a completed result with no matches rather than a job that fails and
    is redelivered forever.

    The counts are the measurement, not the contract. They say the detector
    needs rather more than half of this face before it will name one, and that
    *how* the missing part is missing matters as much as how much: a half-frame
    holding the face whole from the top edge finds it, and the same half-frame
    shifted down or left by one placement does not. A dlib that moves that floor
    should move these numbers and nothing else; read a failure here as the
    detector having changed rather than as this stage having broken.

    ``np.ascontiguousarray`` is not decoration. The engine passes this raster
    straight to ``face_recognition``, whose binding takes a C-contiguous array
    and answers a *view* of one with ``compute_face_descriptor(): incompatible
    function arguments`` — an error about argument types, which sends a reader
    looking for a fault in the pixels or the weights. Measured while writing
    this: these same crops as slices of ``image`` detect no face or raise, and
    as contiguous arrays detect the counts above every time. Production slices
    nothing — ``imaging.decode`` builds a fresh raster — and
    ``test_the_decoded_raster_is_contiguous`` is where that is pinned.
    """
    height, width = image.shape[:2]
    anchor_x, anchor_y = anchor
    box_w, box_h = round(size * width), round(size * height)
    left = round(anchor_x * (width - box_w))
    top = round(anchor_y * (height - box_h))
    cropped = np.ascontiguousarray(image[top : top + box_h, left : left + box_w])

    faces = hog_engine.detect(cropped)

    assert len(faces) == expected, f"{crop} of {FIXTURE.name} held {len(faces)} face(s)"
    for face in faces:
        assert face.embedding.shape == (EMBEDDING_DIM,)
        assert np.linalg.norm(face.embedding) == pytest.approx(1.0, abs=1e-5)
