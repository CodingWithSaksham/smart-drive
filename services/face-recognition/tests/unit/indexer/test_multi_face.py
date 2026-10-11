"""Photo-level regression suite for the multi-face path: detect → match → one result.

Where the neighbouring modules stop. ``tests/unit/indexer/test_pipeline_detect.py``
covers detection and per-face embedding — one photo's faces, before the index is
asked — and ``tests/unit/indexer/test_matching.py`` covers the union, the
smallest-distance collapse and the configured values, over faces it built by
hand. What neither can show on its own is the seam between them: one photo going
through the real :func:`~indexer.pipeline.detect_faces` and the real
:func:`~indexer.matching.match_faces` to the single result Events reads.

That seam is this module's whole subject, and nothing here restates a
neighbour's: per-face detection and vector validation are the pipeline module's,
the union and the ordering rules are the matching module's, and the query itself
— the identity filter, the ``LIMIT k`` and the ``<= max_distance`` — is
``tests/integration/test_repositories.py``'s against real pgvector.

Two boundaries stand in for the world: the face engine is scripted
(:class:`ScriptedEngine`, the real engine minus dlib) and the registered-users
index is an in-memory table behind ``nearest_users``' contract
(:class:`RegisteredIndex`). Everything between them is the code under test, and
the faces carry the engine's own normalised 128-D vectors, built at *exact*
cosine distances (:func:`_user_vector`) — so a distance a test asserts is the
geometry it set up rather than a constant a double was told to return.

The photo-level answer is read back through the contract: :func:`_process_photo`
makes the three calls the consumer's success path makes and parses the published
body with :func:`~schemas.messages.parse_result_message`, so what is pinned is
what Events would read — the count, the matches, their order, and the
zero-match answers that are results rather than silence.
"""

from __future__ import annotations

import math
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any
from uuid import UUID

import cv2
import numpy as np
import pytest

from config import config
from indexer import matching
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceEngine
from indexer.matching import match_faces
from indexer.pipeline import detect_faces
from indexer.results import publish_result
from schemas.messages import JobMessage, parse_result_message

if TYPE_CHECKING:
    from config import Config
    from schemas.messages import ResultMessage

pytestmark = pytest.mark.unit

# Five users. The ids are the tiebreak in the result's ordering, so they are
# fixed rather than generated.
_ALICE = UUID(int=1)
_BOB = UUID(int=2)
_CAROL = UUID(int=3)
_DAVE = UUID(int=4)
_ERIN = UUID(int=5)

# The job every photo in this module answers. Its three correlation values are
# distinct, because a test for one of them should not pass on a shared value.
_JOB = JobMessage(
    schema_version="1.0",
    job_key="evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/photo:b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
    event_id="5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f",
    photo_id="b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d",
    bucket="smartdrive-event-photos",
    object_key="events/5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/b7a1c2d3.jpg",
    enqueued_at=1_730_000_000,
)

# The session the matcher is handed. The index double ignores it — nothing in
# this module opens a database — but the stage's signature requires one.
_SESSION: Any = object()

# A frozen publication time, so a body is a function of the photo alone.
_PROCESSED_AT = 1_730_000_004

_FIRST_BOX = (10, 90, 80, 20)  # dlib's order: top, right, bottom, left


# ── The photo and its vectors ─────────────────────────────────────────────────


def _photo_bytes() -> bytes:
    """The bytes of the photo under test: a real PNG the shared decode reads.

    The engine is scripted, so no pixel decides how many faces come back — but
    the bytes are a real image because the one step between the engine and this
    module that is *not* doubled is the decode, and it has to be given something
    it can bound and read.
    """
    image = np.zeros((16, 16, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = 200, 20, 30
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _basis(index: int) -> np.ndarray:
    """The unit vector along dimension ``index``, as the engine would emit it."""
    vector = np.zeros(EMBEDDING_DIM, dtype=np.float32)
    vector[index] = 1.0
    return vector


def _face_vector(slot: int) -> np.ndarray:
    """The vector of the face in ``slot``: a basis vector of the face's own plane.

    Each face owns the dimensions ``2 * slot`` and ``2 * slot + 1``, and every
    user vector built against it lives in that plane (:func:`_user_vector`). The
    planes are orthogonal, so a user near one face sits at cosine distance 1.0
    from every other face — a face's own users are the only candidates it can
    have, which is what makes a per-face assertion unambiguous rather than
    dependent on the rest of the photo.
    """
    return _basis(2 * slot)


def _user_vector(slot: int, distance: float) -> np.ndarray:
    """A stored embedding at exactly ``distance`` cosine distance from ``slot``'s face.

    The vector is ``(cos θ, sin θ)`` in the face's plane, with ``cos θ = 1 -
    distance``, so its dot product with the face's vector is ``1 - distance``
    and the cosine distance is the value asked for. Exactly, not approximately:
    every distance this suite uses is a dyadic rational (0.125, 0.25, 0.375,
    0.5, 0.75), whose ``1 - distance`` is representable in binary floating
    point. The number the query computes, the contract carries and a test
    asserts is therefore one value rather than three roundings of it, and a
    threshold test placed at the boundary is a boundary.
    """
    cosine = 1.0 - distance
    sine = math.sqrt(max(0.0, 1.0 - cosine * cosine))
    vector = np.zeros(EMBEDDING_DIM, dtype=np.float32)
    vector[2 * slot] = cosine
    vector[2 * slot + 1] = sine
    return vector


def _face(slot: int) -> DetectedFace:
    """One face of the photo, in the slot whose plane its own users are built in."""
    top = _FIRST_BOX[0] + 50 * slot
    return DetectedFace(
        index=slot,
        bbox=(top, _FIRST_BOX[1], top + 70, _FIRST_BOX[3]),
        embedding=_face_vector(slot),
    )


# ── The two doubles ───────────────────────────────────────────────────────────


@dataclass
class ScriptedEngine(InferenceEngine):
    """The dlib boundary with the detector's answer decided by the test.

    A real engine minus its model: constructed the same way, overriding only the
    calls that would import dlib. The answer is deterministic — the same script
    on every run — so a photo-level result that matches is reproducible rather
    than merely equal on one machine. ``detections`` counts the passes over the
    photo, so a test can tell one detection of five faces from five detections of
    one, and ``embeds`` counts the per-face re-embeddings a pipeline can be
    tempted into making — a second pass over the same raster, per face, which is
    the shape this service's predecessor ran.
    """

    faces: list[DetectedFace] = field(default_factory=list)
    detections: int = 0
    embeds: int = 0

    def __post_init__(self) -> None:
        super().__init__()

    def initialize(self) -> None:
        """A no-op: this double loads no weights."""

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        self.detections += 1
        return list(self.faces)

    def embed(self, image: np.ndarray, bbox: Any) -> np.ndarray:
        """Counted, and answered with a vector: a re-embedding per face must be visible.

        Nothing in the healthy path calls this — the engine embeds each face
        inside ``detect`` — so the counter exists to make a pipeline that went
        back for a second pass over the raster show up as a number rather than
        as silence.
        """
        self.embeds += 1
        return _basis(self.embeds % EMBEDDING_DIM)


def _cosine_distance(query: np.ndarray, row: np.ndarray) -> float:
    """Cosine distance between two vectors — pgvector's ``<=>``, in float64.

    Computed through both norms, as the database computes it, rather than as a
    bare dot product: every row here happens to be a unit vector, but a double
    that assumed that would report a wrong distance the day a test stored
    something else.
    """
    denominator = float(np.linalg.norm(query) * np.linalg.norm(row))
    return 1.0 - float(np.dot(query, row)) / denominator


class RegisteredIndex:
    """The registered-users table, in memory, behind ``nearest_users``' contract.

    Faithful in the order of its operations, which is the part that is easy to
    get wrong: ``database/repositories.py`` orders by distance and applies
    ``LIMIT k`` **in SQL**, then drops the rows past ``max_distance`` afterwards
    — so a user outside the top ``k`` is not rescued by being inside the
    threshold. It deliberately does not model the identity triple: which stored
    vectors are comparable is Task 5's assertion against real pgvector and
    Task 22's wiring check, not a property of this seam.

    Rows are what registration stores; a tie in distance is broken by the user
    id so the double is a function of its rows. ``queries`` keeps the embeddings
    the matcher asked about, in the order it asked — that record is how a test
    reads which vector reached the index for which face.
    """

    def __init__(self) -> None:
        self.rows: dict[UUID, np.ndarray] = {}
        self.queries: list[Any] = []

    def register(self, user_id: UUID, embedding: np.ndarray) -> None:
        """One user's stored vector — the row a registration writes."""
        self.rows[user_id] = np.asarray(embedding, dtype=np.float64)

    def search(self, embedding: Any, *, k: int, max_distance: float) -> list[tuple[UUID, float]]:
        """The ``k`` nearest users, nearest first, then everything past the cap dropped."""
        query = np.asarray(embedding, dtype=np.float64)
        ranked = sorted(
            ((user_id, _cosine_distance(query, row)) for user_id, row in self.rows.items()),
            key=lambda row: (row[1], row[0]),
        )
        return [row for row in ranked[:k] if row[1] <= max_distance]


@pytest.fixture
def index(monkeypatch: pytest.MonkeyPatch) -> RegisteredIndex:
    """``nearest_users`` answered from an in-memory table.

    Patched at the name the matching stage imported, so a test registers users
    and processes a photo without handing either stage a fourth parameter that
    exists only for tests.
    """
    registered = RegisteredIndex()

    async def nearest_users(
        session: Any,
        embedding: Any,
        *,
        model_name: str,
        model_version: str,
        preprocessing_version: str,
        k: int,
        max_distance: float,
    ) -> list[tuple[UUID, float]]:
        registered.queries.append(embedding)
        return registered.search(embedding, k=k, max_distance=max_distance)

    monkeypatch.setattr(matching, "nearest_users", nearest_users)
    return registered


@pytest.fixture
def settings() -> Config:
    """The deployment's settings, with values this suite chose.

    The process config carries 0.6 and 5 (``tests/conftest.py``); neither is
    reused, so a stage that read the module singleton instead of the injected
    settings would fail here rather than pass on a shared default.
    """
    return config.model_copy(
        update={"match_max_distance": 0.42, "match_neighbours": 5, "max_image_pixels": 1_000_000}
    )


@pytest.fixture
def engine() -> ScriptedEngine:
    return ScriptedEngine()


async def _process_photo(
    photo: bytes, *, engine: InferenceEngine, settings: Config
) -> ResultMessage:
    """One photo through the seam, answered as the result Events would read it.

    The three calls the consumer's success path makes — detect, match, publish —
    with the two true boundaries doubled by the caller. What comes back is the
    published body read through the contract rather than the pair the stages
    returned, because the photo-level answer *is* the message: its count, its
    matches and their order are what a test should have to agree with.
    """
    faces = detect_faces(photo, engine=engine, settings=settings)
    matches = await match_faces(_SESSION, faces, settings=settings)
    bodies: list[str] = []

    async def publisher(body: str) -> None:
        bodies.append(body)

    await publish_result(
        _JOB,
        publisher=publisher,
        faces_detected=len(faces),
        matches=matches,
        processed_at=_PROCESSED_AT,
    )
    (body,) = bodies
    return parse_result_message(body)


# ── The photo's faces: none, one, several ─────────────────────────────────────


async def test_a_photo_with_no_faces_is_a_completed_result_and_the_index_is_never_asked(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """Nobody is in the photo: a result with nothing in it, and nothing to compare.

    The two empty answers the stages on either side can give — no faces found,
    no users matched — have to compose into ``completed`` rather than into a
    silence or a failure. A result that is never published reads to Events as a
    job still in flight, and the index is not asked at all, so whatever state it
    is in cannot turn a face-free photo into a failed job.
    """
    engine.faces = []
    index.register(_ALICE, _user_vector(slot=0, distance=0.25))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert result.status == "completed"
    assert result.error is None
    assert result.faces_detected == 0
    assert result.matches == []
    assert index.queries == []


async def test_a_photo_of_one_person_reports_the_one_user_the_index_holds(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """One face, one registered user, one match — at the distance between the two vectors."""
    engine.faces = [_face(0)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.25))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert result.status == "completed"
    assert result.faces_detected == 1
    assert [match.user_id for match in result.matches] == [_ALICE]
    assert [match.distance for match in result.matches] == pytest.approx([0.25])


async def test_every_person_in_a_photo_appears_in_the_photo_level_result(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """Three faces, three registered users: all three come out, ordered by distance.

    The acceptance shape of the multi-face requirement at the level it is
    stated: one photo, several people, and everyone in it recognised in the
    single result the photo produces. A stage that stopped at the first face, or
    that reported one user per photo, would pass each neighbour's tests and fail
    this one.
    """
    engine.faces = [_face(0), _face(1), _face(2)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.25))
    index.register(_BOB, _user_vector(slot=1, distance=0.375))
    index.register(_CAROL, _user_vector(slot=2, distance=0.125))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert result.faces_detected == 3
    assert [match.user_id for match in result.matches] == [_CAROL, _ALICE, _BOB]
    assert [match.distance for match in result.matches] == pytest.approx([0.125, 0.25, 0.375])


async def test_a_photo_of_strangers_beside_a_known_person_reports_only_the_known_one(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """A crowd is not a problem: the count is everyone found, the matches are who we know.

    The strangers sit in their own planes, at cosine distance 1.0 from the one
    registered vector, so they are candidates past any threshold — and the
    answer still reports the three faces that were detected beside the one user
    that was matched.
    """
    engine.faces = [_face(0), _face(1), _face(2)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.25))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert result.faces_detected == 3
    assert [match.user_id for match in result.matches] == [_ALICE]
    assert [match.distance for match in result.matches] == pytest.approx([0.25])


# ── The seam: every face reaches the index with its own vector ────────────────


async def test_every_face_is_compared_with_the_vector_the_engine_produced_for_it(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """One query per face, each carrying that face's own vector, across two boundaries.

    The pairing of a face with its embedding is made inside the engine and has
    to survive detect and match to reach the index. A stage that compared one
    face's vector twice, or that paired a vector with the wrong face, would
    report somebody who is not in the photo and leave whoever is unmatched — and
    each user here is built against exactly one of the three faces, so a wrong
    pairing cannot land on the same answer.
    """
    faces = [_face(0), _face(1), _face(2)]
    engine.faces = faces
    for slot, user_id in enumerate((_ALICE, _BOB, _CAROL)):
        index.register(user_id, _user_vector(slot=slot, distance=0.25))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert len(index.queries) == 3
    for queried, face in zip(index.queries, faces, strict=True):
        assert np.array_equal(queried, face.embedding)
    assert len(result.matches) == 3


async def test_the_photo_is_read_once_and_no_face_is_re_embedded(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """One pass over the photo, then one query per face it gave up.

    The decode-and-detect step is the expensive one — one raster, one HOG pass
    over it — so it happens once per photo, and the per-face cost is the index
    queries. Going back to the raster once per face to embed it again would
    multiply the work by the size of the crowd, decode the same bytes five
    times, and produce vectors that the detection never answered with.
    """
    engine.faces = [_face(slot) for slot in range(5)]

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert engine.detections == 1
    assert engine.embeds == 0
    assert len(index.queries) == 5
    assert result.faces_detected == 5


# ── Aggregation across the photo's faces ──────────────────────────────────────


async def test_two_detections_of_one_person_collapse_to_one_match_at_the_smaller_distance(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """One person found twice: two faces counted, one match, at the better distance.

    The two faces are deliberately not the same vector — the same person
    photographed at two places gives two different embeddings, and it is the
    aggregation that has to collapse them, not an equality check that happened
    to see identical bytes. Both distances sit inside the threshold, so the one
    that is absent from the answer was dropped by the collapse rather than by
    the cap, and the *better* distance is the one found first: a collapse that
    kept the last distance it saw, rather than the smallest, would report 0.375.
    """
    engine.faces = [
        DetectedFace(index=0, bbox=_FIRST_BOX, embedding=_user_vector(slot=0, distance=0.25)),
        DetectedFace(
            index=1, bbox=(120, 90, 190, 20), embedding=_user_vector(slot=0, distance=0.375)
        ),
    ]
    index.register(_ALICE, _face_vector(0))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    # The premise, not the property: two different embeddings for one person.
    assert not np.array_equal(engine.faces[0].embedding, engine.faces[1].embedding)
    assert result.faces_detected == 2
    assert len(result.matches) == 1
    assert [match.user_id for match in result.matches] == [_ALICE]
    assert [match.distance for match in result.matches] == pytest.approx([0.25])


async def test_the_nearer_user_is_reported_first_across_the_photos_faces(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """Ordered by distance, not by the order the faces were found; lower is first.

    ``_ALICE`` belongs to the first face and ``_BOB`` to the second, at a larger
    distance — and ``_BOB`` comes first. A result that relabelled a distance as
    a higher-is-better score, or that ordered by face, would put ``_ALICE``
    first; the values themselves are the geometry between the vectors, so the
    assertion is on both sides of the inversion.
    """
    engine.faces = [_face(0), _face(1)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.375))
    index.register(_BOB, _user_vector(slot=1, distance=0.125))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert [match.user_id for match in result.matches] == [_BOB, _ALICE]
    assert [match.distance for match in result.matches] == pytest.approx([0.125, 0.375])


# ── Nobody matched, and the boundaries a deployment configures ────────────────


async def test_a_photo_nobody_has_registered_for_is_a_completed_result_with_no_matches(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """An empty index is not a failure, and the query still ran.

    The faces were found and compared — two queries, one per face — and every
    one of them came back empty. That is a photo full of strangers, published as
    a completed result with no matches, not a job that went wrong.
    """
    engine.faces = [_face(0), _face(1)]

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert result.status == "completed"
    assert result.error is None
    assert result.faces_detected == 2
    assert result.matches == []
    assert len(index.queries) == 2


async def test_a_photo_whose_only_candidate_is_past_the_threshold_matches_nobody(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """A registered user who is not this person is a match the threshold removes.

    The row is real and the distance is real — 0.75, well past the configured
    0.42 — so the empty answer comes from the cut the deployment asked for
    rather than from an index with nothing in it.
    """
    engine.faces = [_face(0)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.75))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    assert result.status == "completed"
    assert result.faces_detected == 1
    assert result.matches == []


async def test_the_threshold_includes_a_user_at_exactly_the_configured_distance(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """Both sides of the boundary, at the distance the index itself reported.

    The query's cut is ``<= max_distance`` — Task 5 pins it against real
    pgvector — and what is asserted here is the photo-level consequence with the
    deployment's own value: the same photo still matches under a cap equal to
    the distance, and does not under a cap a hair below it. The two caps are
    derived from the reported number rather than written as literals, so what is
    compared is the boundary and not the last bit of a float.
    """
    engine.faces = [_face(0)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.25))
    photo = _photo_bytes()

    porous = settings.model_copy(update={"match_max_distance": 0.9})
    reported = await _process_photo(photo, engine=engine, settings=porous)
    assert len(reported.matches) == 1
    distance = reported.matches[0].distance

    at_the_cap = settings.model_copy(update={"match_max_distance": distance})
    still_matched = await _process_photo(photo, engine=engine, settings=at_the_cap)
    assert [match.user_id for match in still_matched.matches] == [_ALICE]

    just_under = settings.model_copy(update={"match_max_distance": distance - 1e-6})
    assert (await _process_photo(photo, engine=engine, settings=just_under)).matches == []


async def test_the_neighbour_cap_bounds_each_face_but_not_the_photo(
    engine: ScriptedEngine, index: RegisteredIndex, settings: Config
) -> None:
    """``match_neighbours`` limits one face's candidates, not the photo's result.

    Three users near the first face and two near the second, with the cap at
    two: the third-nearest user of the first face is not in the answer, and the
    photo's result still holds four users — more than the cap. The threshold is
    set high enough that it removes nobody, so the one user who is absent was
    dropped by the cap, and a result capped across the whole photo would read as
    "these are all the people we know here".
    """
    settings = settings.model_copy(update={"match_neighbours": 2, "match_max_distance": 0.9})
    engine.faces = [_face(0), _face(1)]
    index.register(_ALICE, _user_vector(slot=0, distance=0.125))
    index.register(_BOB, _user_vector(slot=0, distance=0.25))
    index.register(_CAROL, _user_vector(slot=0, distance=0.375))
    index.register(_DAVE, _user_vector(slot=1, distance=0.125))
    index.register(_ERIN, _user_vector(slot=1, distance=0.25))

    result = await _process_photo(_photo_bytes(), engine=engine, settings=settings)

    matched = {match.user_id for match in result.matches}
    assert matched == {_ALICE, _BOB, _DAVE, _ERIN}
    assert _CAROL not in matched
    assert len(result.matches) == 4 > settings.match_neighbours
