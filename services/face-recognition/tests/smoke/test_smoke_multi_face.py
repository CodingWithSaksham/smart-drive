"""Smoke: the real dlib engine over a two-person photo, through the photo-level seam.

Every other module substitutes a stand-in for ``face_recognition``; this one does
not. It runs the real HOG detector and ResNet encoder over a photo holding two
faces and takes those vectors through detection and matching, because the
distances between real embeddings are the numbers a threshold is set against and
a stub cannot produce them: the unit suite decides a distance of 0.125 by
construction, and only here does anything check what dlib actually answers for
two faces in one image.

**The two-person photo is derived at run time, not committed.** ``tests/data``
holds one real portrait, and a second person's photograph would be a second
licence and a second README entry there — the addendum also asks that no large
binary be added without a stated reason. So the fixture is the committed
portrait stacked under itself. A vertical composite is measured to detect as
exactly two faces; a side-by-side one does not (it reads as four, two of them at
the seam), which is why this stacks.

Marked ``smoke`` so CI can run it as its own group: it needs the model weights
and no service. Measured here: loading them is ~0.8 s, and each detection below
is ~0.5 s.
"""

from __future__ import annotations

from pathlib import Path
from typing import Any
from uuid import UUID

import cv2
import numpy as np
import pytest

from config import config
from indexer import matching
from indexer.inference import EMBEDDING_DIM, InferenceEngine
from indexer.matching import match_faces
from indexer.pipeline import detect_faces

pytestmark = pytest.mark.smoke

FIXTURE = Path(__file__).parent.parent / "data" / "sample_face.jpg"

_ALICE = UUID(int=1)

# The session the matcher is handed. The index double ignores it — nothing in
# this module opens a database — but the stage's signature requires one.
_SESSION: Any = object()

# A unit vector that is not this fixture's face, standing in for a registered
# user who is somebody else. Synthetic on purpose: a second real photograph
# would be a second licence and a second data-directory entry, and all this
# needs is a vector the engine's output is not near. The distance from the real
# embeddings to it is asserted in the test rather than assumed.
_STRANGER = np.random.RandomState(7).randn(128).astype(np.float32)
_STRANGER /= np.linalg.norm(_STRANGER)

# The cosine distance below which two detections are the same person Found
# twice. Measured on this fixture, which is what sets the bound: two copies of
# the one face come out 0.0 apart (the copies are the same pixels), while the
# same photo handed to the engine with its channels swapped comes out 0.0077
# apart. A bound loose enough to accept the second would let a colour-order
# regression pass, so it sits between them.
_SAME_PERSON = 0.001


# ── The engine, the photo and the index ───────────────────────────────────────


@pytest.fixture(scope="module")
def engine() -> InferenceEngine:
    """The real engine, initialized once: loading dlib's weights is the slow part.

    ``test_smoke_inference`` carries the same fixture for the same reason, and the
    duplicate costs this module nothing: the weights are loaded by the import,
    which a process does once, so whichever module asks second pays only the
    32x32 startup probe (measured: 0.0000 s against 0.82 s for the first).
    """
    engine = InferenceEngine()
    engine.initialize()
    return engine


@pytest.fixture(scope="module")
def portrait() -> np.ndarray:
    """The committed photo decoded to RGB — the engine's only accepted colour order.

    A file that will not decode fails here rather than at the detector, so a
    fixture that is not an image at all is reported as exactly that, the way the
    single-face smoke module reports it.
    """
    bgr = cv2.imdecode(np.frombuffer(FIXTURE.read_bytes(), dtype=np.uint8), cv2.IMREAD_COLOR)
    if bgr is None or bgr.size == 0:
        pytest.fail(
            f"{FIXTURE} is not a decodable image ({FIXTURE.stat().st_size} bytes). "
            f"Run `file {FIXTURE}`: a saved error page reads as text here, and this "
            "smoke test cannot mean anything until it is replaced with a real photograph."
        )
    return cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB)


@pytest.fixture(scope="module")
def two_person_photo(portrait: np.ndarray) -> bytes:
    """The portrait stacked under itself, as the bytes a job's photo arrives as.

    PNG because it is lossless: the engine is handed the composite's pixels and
    not a re-encode of them, and each copy of the face stays a copy — measured,
    the encoder's own answer for the two boxes differs by ~2e-4 in cosine
    distance rather than being one vector twice.
    """
    stacked = np.concatenate([portrait, portrait], axis=0)
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(stacked, cv2.COLOR_RGB2BGR))
    assert encoded, "the composite must encode"
    return buffer.tobytes()


class RegisteredIndex:
    """The registered-users table, in memory — just enough of ``nearest_users``.

    Deliberately small: rows are ranked by cosine distance, the ``k`` nearest
    are kept and the rows past ``max_distance`` are dropped. Its fidelity is not
    what a smoke test is checking — the SQL half is pinned against real pgvector
    (Task 5) and the photo-level composition in
    ``tests/unit/indexer/test_multi_face.py``. What this module adds is the real
    model's own numbers, which are what decide whether the same person found
    twice collapses to one row and whether a stranger's vector is cut.
    """

    def __init__(self) -> None:
        self.rows: dict[UUID, np.ndarray] = {}

    def register(self, user_id: UUID, embedding: np.ndarray) -> None:
        self.rows[user_id] = np.asarray(embedding, dtype=np.float64)

    async def __call__(
        self,
        session: Any,
        embedding: Any,
        *,
        model_name: str,
        model_version: str,
        preprocessing_version: str,
        k: int,
        max_distance: float,
    ) -> list[tuple[UUID, float]]:
        """The query, answered from the rows: nearest first, capped, then cut."""
        query = np.asarray(embedding, dtype=np.float64)
        ranked = sorted(
            (
                (
                    user_id,
                    1.0
                    - float(np.dot(query, row))
                    / (float(np.linalg.norm(query)) * float(np.linalg.norm(row))),
                )
                for user_id, row in self.rows.items()
            ),
            key=lambda row: (row[1], row[0]),
        )
        return [row for row in ranked[:k] if row[1] <= max_distance]


@pytest.fixture
def registered(monkeypatch: pytest.MonkeyPatch) -> RegisteredIndex:
    """``nearest_users`` answered from an in-memory table."""
    index = RegisteredIndex()
    monkeypatch.setattr(matching, "nearest_users", index)
    return index


# ── The composite is what it claims to be ─────────────────────────────────────


def test_the_two_person_photo_holds_two_faces(
    engine: InferenceEngine, two_person_photo: bytes
) -> None:
    """Fixture integrity: two faces, in two places, with two different vectors.

    A composite that detected as one face would make every assertion below pass
    or fail for reasons that have nothing to do with the pipeline — the same
    guard the single-face smoke module puts on its own fixture. It also pins
    what "the same person twice" means here: two vectors that are near-identical
    without being equal, so the collapse in the next test is the aggregation's
    doing and not an equality check.
    """
    faces = detect_faces(two_person_photo, engine=engine, settings=config)

    assert len(faces) == 2, f"expected two faces in the composite, found {len(faces)}"
    # Both faces carry a vector of the engine's own shape, and the two are not
    # the same vector — the two properties a face still has. What used to be
    # asserted here as well, ``face.index`` and ``face.bbox``, described fields
    # the engine no longer carries: neither had a reader outside the tests.
    for face in faces:
        assert face.embedding.shape == (EMBEDDING_DIM,)
    assert not np.array_equal(faces[0].embedding, faces[1].embedding)


# ── The photo-level result, with real vectors ─────────────────────────────────


async def test_a_photo_of_one_person_found_twice_collapses_to_the_one_user(
    engine: InferenceEngine,
    portrait: np.ndarray,
    two_person_photo: bytes,
    registered: RegisteredIndex,
) -> None:
    """The same person in one photo twice: two faces detected, one user matched.

    The registered row is the embedding of the portrait itself — what signup
    would have stored from that same photograph — so this is the smallest real
    end-to-end this seam has: the real detector finds the person at two
    positions, the real encoder gives two different vectors for them, and the
    aggregation reports the one user at the better of the two distances. A stage
    that dropped all but the first face would pass every stub-based test and
    still get this photo right; one that reported a user per face would not.

    The distance bound is the one thing here a stub cannot stand in for: it is
    the real embedding the pipeline produced being compared against a real
    embedding, so a pipeline that handed the engine the wrong channel order
    would move it past the bound (measured at 0.0077 for this fixture) while
    every doubled test stayed green.
    """
    # The engine's own answer for the committed portrait — the row registration
    # would hold for this user.
    registered.register(_ALICE, engine.detect(portrait)[0].embedding)

    faces = detect_faces(two_person_photo, engine=engine, settings=config)
    matches = await match_faces(_SESSION, faces, settings=config)

    assert len(faces) == 2
    assert [match.user_id for match in matches] == [_ALICE]
    assert matches[0].distance < _SAME_PERSON, (
        f"the detections of one person are {matches[0].distance:.4f} apart, "
        "which is not the same person any more"
    )


async def test_a_photo_of_a_person_the_index_does_not_hold_matches_nobody(
    engine: InferenceEngine, two_person_photo: bytes, registered: RegisteredIndex
) -> None:
    """A real photo against a row that is somebody else: the threshold cuts it.

    The premise is asserted rather than assumed — and for every face, since the
    empty answer has to hold for all of them: the stranger's vector really is
    farther from each detected face than the deployment's threshold allows, so
    the empty answer is the cut and not an accident of the fixture. What this
    pins is that two real 128-D vectors from different people are far apart —
    measured around 0.97 — which is the number the configured threshold has to
    sit under to mean anything.
    """
    registered.register(_ALICE, _STRANGER)

    faces = detect_faces(two_person_photo, engine=engine, settings=config)
    matches = await match_faces(_SESSION, faces, settings=config)

    for face in faces:
        distance = 1.0 - float(np.dot(face.embedding.astype(np.float64), _STRANGER))
        assert distance > config.match_max_distance
    assert matches == []
