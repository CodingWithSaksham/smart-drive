"""Unit tests for the matching stage in ``indexer/matching``.

The repository function is stubbed, so nothing here reaches a database: the
tests decide which users each face is near, and at what distance. What is under
test is the layer above the query — the union across a photo's faces collapsed
to each user's smallest distance, in an order that does not depend on which face
or candidate was seen first, and the pass-through of the values the deployment
configured.

The threshold and the neighbour cap themselves belong to ``nearest_users``. Its
``<= max_distance`` and its ``.limit(k)`` were tested against real pgvector in
``tests/integration/test_repositories.py`` (Task 5); the boundary asserted here
is only what this stage *sends* it.
"""

from __future__ import annotations

import inspect
from dataclasses import dataclass, field
from itertools import permutations, product
from typing import Any
from uuid import UUID

import numpy as np
import pytest

from config import Config, config
from database.repositories import IncompatibleVectorError
from indexer import matching
from indexer.inference import EMBEDDING_DIM, DetectedFace
from indexer.matching import match_faces
from indexer.pipeline import PipelineError
from schemas.messages import Match

pytestmark = pytest.mark.unit

# Six users, so a stub answer can be wider than any configured neighbour cap.
_A = UUID(int=1)
_B = UUID(int=2)
_C = UUID(int=3)
_D = UUID(int=4)
_E = UUID(int=5)
_F = UUID(int=6)


# ── Fixtures and doubles ──────────────────────────────────────────────────────


def _vector(seed: int) -> np.ndarray:
    """A distinct unit vector shaped like the engine's own output."""
    vector = np.random.RandomState(seed).randn(EMBEDDING_DIM)
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _face(seed: int) -> DetectedFace:
    """One detected face whose embedding no other seed reproduces."""
    return DetectedFace(index=seed, bbox=(0, 0, 0, 0), embedding=_vector(seed))


def _key(embedding: Any) -> bytes:
    """The key a stub answer is filed under: the vector's own bytes."""
    return np.asarray(embedding).tobytes()


@dataclass(frozen=True)
class RecordedCall:
    """One call to ``nearest_users``, exactly as the stage made it.

    The embedding is excluded from the generated ``__eq__`` and ``__repr__``,
    the way ``DetectedFace`` excludes its own: comparing arrays with ``==``
    answers with an array rather than a bool, and a failure message that dumps
    128 floats buries the assertion it is reporting. Tests read it attribute by
    attribute instead.
    """

    session: Any
    embedding: Any = field(repr=False, compare=False)
    model_name: str
    model_version: str
    preprocessing_version: str
    k: int
    max_distance: float


class StubRepository:
    """``nearest_users`` with its answers and its failure decided by the test.

    The stage imported the function into its own module, so the fixture patches
    that name rather than handing a double to the stage: the stage's inputs stay
    the three the brief names — the session, the faces and the settings — and a
    seam that existed only for tests would be a fourth.
    """

    def __init__(self) -> None:
        self.answers: dict[bytes, list[tuple[UUID, float]]] = {}
        self.calls: list[RecordedCall] = []
        self.failure: BaseException | None = None
        self.fail_on_call: int = 1

    def answer(self, face: DetectedFace, *candidates: tuple[UUID, float]) -> None:
        """The ``(user_id, distance)`` rows the repository returns for ``face``."""
        self.answers[_key(face.embedding)] = list(candidates)

    async def nearest_users(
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
        self.calls.append(
            RecordedCall(
                session=session,
                embedding=embedding,
                model_name=model_name,
                model_version=model_version,
                preprocessing_version=preprocessing_version,
                k=k,
                max_distance=max_distance,
            )
        )
        if self.failure is not None and len(self.calls) == self.fail_on_call:
            raise self.failure
        return list(self.answers.get(_key(embedding), []))


@pytest.fixture
def repository(monkeypatch: pytest.MonkeyPatch) -> StubRepository:
    stub = StubRepository()
    monkeypatch.setattr(matching, "nearest_users", stub.nearest_users)
    return stub


@pytest.fixture
def settings() -> Config:
    """The deployment's settings, with values this test chose.

    ``config`` as built from ``tests/conftest.py`` carries 0.6 and 5, and the
    model identity is the dlib triple, so a stage that hard-coded any of those
    would pass a test that reused them. Every field this stage reads is set to a
    value the module could not have known instead.
    """
    return config.model_copy(
        update={
            "match_max_distance": 0.42,
            "match_neighbours": 3,
            "face_model_name": "test-model",
            "face_model_version": "9.9",
            "face_preprocessing_version": "7.7",
        }
    )


@pytest.fixture
def session() -> Any:
    """A stand-in for the worker's session: the stub never uses it."""
    return object()


# ── The empty answers ─────────────────────────────────────────────────────────


@pytest.mark.parametrize("faces", [[], ()], ids=["list", "tuple"])
async def test_no_faces_is_an_empty_result_and_the_index_is_never_asked(
    faces: Any, session: Any, settings: Config, repository: StubRepository
) -> None:
    """A photo nobody is in asks the index nothing, so nothing there can fail it.

    No face means no comparison to make, so the stage does not query at all — an
    incompatible index cannot turn a legitimate no-face photo into a failed job.
    The first job that has a face reports it.
    """
    repository.failure = IncompatibleVectorError("stored embeddings are incompatible")

    assert await match_faces(session, faces, settings=settings) == []
    assert repository.calls == []


async def test_no_qualifying_candidates_is_an_empty_result_not_an_error(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """``nearest_users`` already dropped everything past the threshold; its empty answer is final."""
    face = _face(seed=1)

    assert await match_faces(session, [face], settings=settings) == []
    assert len(repository.calls) == 1


# ── One face's answer ─────────────────────────────────────────────────────────


async def test_a_faces_rows_come_back_as_contract_matches(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """The result is the contract's own ``Match``, one per row, with its values intact.

    ``Match`` is ``{user_id, distance}`` in ``schemas/messages.py``; inventing a
    second pair shape here would put two definitions of the same thing on the
    path. The exact values are what the equality pins, and the field *types* are
    deliberately not asserted: ``Match``'s annotations are enforced by pydantic
    whatever this stage passes — measured: wrapping the id in ``str()`` before
    constructing the ``Match`` leaves every test in this module green — so an
    ``isinstance`` check here would hold no matter what the module did. Whether
    the repository's ``user_id`` really is a ``UUID`` is asserted where it comes
    back from the query, against real pgvector
    (``tests/integration/test_repositories.py``).
    """
    face = _face(seed=1)
    repository.answer(face, (_A, 0.19), (_B, 0.55))

    matches = await match_faces(session, [face], settings=settings)

    assert matches == [Match(user_id=_A, distance=0.19), Match(user_id=_B, distance=0.55)]
    assert isinstance(matches[0], Match)


async def test_a_smaller_distance_is_the_better_match_and_comes_first(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Lower is better, and the result is ordered by it.

    The stub answers out of order on purpose: ``nearest_users`` orders within one
    face's candidates, but the union across a photo's faces needs an order of
    this stage's own, so the stage sorts rather than trusting what it is handed.
    """
    face = _face(seed=1)
    repository.answer(face, (_B, 0.55), (_A, 0.19))

    matches = await match_faces(session, [face], settings=settings)

    assert [match.distance for match in matches] == [0.19, 0.55]
    assert matches[0].user_id == _A


async def test_a_distance_is_never_relabelled_as_a_higher_is_better_score(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """#15 and #25: the value is the index's distance, not a confidence.

    A confidence ranks the other way round, so emitting one would invert what a
    match means. The value passes through unchanged and the result carries the
    contract's two fields and no third score.
    """
    face = _face(seed=1)
    repository.answer(face, (_A, 0.25))

    (match,) = await match_faces(session, [face], settings=settings)

    assert match.distance == 0.25
    assert not hasattr(match, "confidence")
    assert set(Match.model_fields) == {"user_id", "distance"}


# ── Every face is asked, with its own vector ─────────────────────────────────


async def test_every_face_is_queried_with_its_own_embedding(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """One query per face, in the order the faces arrived, with the session handed over.

    The three vectors are distinct, so a stage that queried one embedding three
    times — or skipped a face — fails the per-call comparison rather than
    quietly reading downstream as a face that matched nobody.
    """
    faces = [_face(seed=seed) for seed in (1, 2, 3)]

    await match_faces(session, faces, settings=settings)

    assert len(repository.calls) == 3
    for call, face in zip(repository.calls, faces, strict=True):
        assert call.session is session
        assert np.array_equal(call.embedding, face.embedding)


# ── The configured values are passed through, not invented ───────────────────


@pytest.mark.parametrize(("neighbours", "max_distance"), [(3, 0.42), (11, 0.9)])
async def test_the_configured_neighbour_count_and_threshold_are_sent_to_the_query(
    neighbours: int, max_distance: float, session: Any, repository: StubRepository
) -> None:
    """The query's ``k`` and ``max_distance`` are the injected settings, never literals.

    Neither value has a code default (#16), so there is no fallback to test —
    what this pins is that whatever the deployment configured is what the query
    is asked with. The two parameter sets both differ from each other and from
    the process config the test environment carries.
    """
    settings = config.model_copy(
        update={"match_neighbours": neighbours, "match_max_distance": max_distance}
    )
    face = _face(seed=1)

    await match_faces(session, [face], settings=settings)

    (call,) = repository.calls
    assert call.k == neighbours
    assert call.max_distance == max_distance


async def test_the_configured_model_identity_is_sent_to_the_query(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """The stored-vector identity is part of the settings, and reaches the query from there.

    The values asserted are the fixture's own, not the dlib triple ``config``
    carries by default: a stage that hard-coded the defaults instead of reading
    the settings would match against vectors from an encoding the deployment did
    not ask for, and a test using the defaults would not notice.

    The preprocessing version is the *derived* one — the configured base with the
    two settings that move the encoding composed onto it — so the value here is
    the base the fixture set plus the knobs it left at their defaults, and a
    stage that asked for the raw base would be querying an identity no
    registration writes (``tests/unit/test_vector_compatibility.py``).
    """
    face = _face(seed=1)

    await match_faces(session, [face], settings=settings)

    (call,) = repository.calls
    assert call.model_name == settings.face_model_name == "test-model"
    assert call.model_version == settings.face_model_version == "9.9"
    assert call.preprocessing_version == settings.recorded_preprocessing_version
    assert call.preprocessing_version == "7.7+det=hog+jit=1"


def test_settings_is_required_with_no_default() -> None:
    """There is no tolerance to fall back on: a call without settings is a TypeError.

    The number of neighbours and the distance cap live in the deployment's
    settings alone; a default on this parameter would be a product decision
    smuggled into the module (#16), which is the same reason ``Config`` requires
    both with no default.
    """
    parameters = inspect.signature(match_faces).parameters

    assert parameters["session"].kind is inspect.Parameter.POSITIONAL_OR_KEYWORD
    assert parameters["faces"].kind is inspect.Parameter.POSITIONAL_OR_KEYWORD
    assert parameters["settings"].kind is inspect.Parameter.KEYWORD_ONLY
    assert parameters["settings"].default is inspect.Parameter.empty


# ── The query's answer is taken as given ─────────────────────────────────────


async def test_the_query_is_not_filtered_a_second_time_by_this_stage(
    session: Any, repository: StubRepository
) -> None:
    """No second threshold and no second cap exist here — the answer is only collapsed.

    ``nearest_users`` applies both, in SQL, and Task 5 tests that against real
    pgvector. A second ``<=`` or ``.limit()`` in this module would be a guard
    that never fires against the current repository — and would mask a real
    change in it the day its own guard changed. So this stub deliberately
    reports what the real repository never would: six rows where the cap is 3,
    one of them past ``max_distance``. A stage that re-filtered would come back
    shorter; this one returns exactly what it was given.
    """
    settings = config.model_copy(update={"match_neighbours": 3, "match_max_distance": 0.42})
    face = _face(seed=1)
    repository.answer(
        face,
        (_A, 0.1),
        (_B, 0.2),
        (_C, 0.3),
        (_D, 0.4),
        (_E, 0.41),
        (_F, 0.99),
    )

    matches = await match_faces(session, [face], settings=settings)

    assert [match.distance for match in matches] == [0.1, 0.2, 0.3, 0.4, 0.41, 0.99]


# ── Aggregation across the photo's faces ─────────────────────────────────────


async def test_two_faces_matching_the_same_user_collapse_to_the_smallest_distance(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """A user is one entry in the result, at that user's best distance across the photo."""
    first, second = _face(seed=1), _face(seed=2)
    repository.answer(first, (_A, 0.31), (_B, 0.5))
    repository.answer(second, (_A, 0.12))

    matches = await match_faces(session, [first, second], settings=settings)

    assert matches == [Match(user_id=_A, distance=0.12), Match(user_id=_B, distance=0.5)]


async def test_a_best_possible_match_at_distance_zero_is_not_overwritten(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """``0.0`` is a real distance, not an absent one.

    It is the only falsy value a distance can legally take, so a "has this user
    been seen yet" test written as ``if not current`` would read "a perfect
    match" as "no match yet" and let a worse face's distance replace it. Both
    directions are covered — a ``0.0`` that arrives first and one that arrives
    later — and either way each user keeps the smallest distance seen.
    """
    first, second = _face(seed=1), _face(seed=2)
    repository.answer(first, (_A, 0.0), (_B, 0.31))
    repository.answer(second, (_A, 0.42), (_B, 0.0))

    matches = await match_faces(session, [first, second], settings=settings)

    assert matches == [Match(user_id=_A, distance=0.0), Match(user_id=_B, distance=0.0)]


async def test_the_collapsed_result_does_not_depend_on_face_or_candidate_order(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Every face order and every candidate order produce one identical result.

    The honest form of the order-independence claim: three faces whose answers
    overlap pairwise, run through all 6 face orders and all 8 combinations of
    candidate orders — 48 orderings of the same evidence — and the collapsed,
    ordered list is the same every time.
    """
    faces = [_face(seed=seed) for seed in (1, 2, 3)]
    repository.answer(faces[0], (_A, 0.4), (_B, 0.2))
    repository.answer(faces[1], (_A, 0.1), (_C, 0.3))
    repository.answer(faces[2], (_B, 0.25), (_C, 0.35))
    original = {key: list(rows) for key, rows in repository.answers.items()}

    expected = [
        Match(user_id=_A, distance=0.1),
        Match(user_id=_B, distance=0.2),
        Match(user_id=_C, distance=0.3),
    ]

    for face_order in permutations(faces):
        answer_orders = product(*(permutations(original[_key(face.embedding)]) for face in faces))
        for candidate_order in answer_orders:
            for face, rows in zip(faces, candidate_order, strict=True):
                repository.answers[_key(face.embedding)] = list(rows)
            assert await match_faces(session, list(face_order), settings=settings) == expected


async def test_a_tie_between_users_has_one_order_in_every_face_order(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Two users at the same distance still have one deterministic order.

    Ordering by distance alone would leave the pair in whichever order the faces
    happened to be processed — a result that moves when the detector's face
    order moves. The tiebreak is the user id, the only other value a match
    carries.
    """
    first, second = _face(seed=1), _face(seed=2)
    repository.answer(first, (_B, 0.3))
    repository.answer(second, (_A, 0.3))

    for face_order in permutations([first, second]):
        assert await match_faces(session, list(face_order), settings=settings) == [
            Match(user_id=_A, distance=0.3),
            Match(user_id=_B, distance=0.3),
        ]


async def test_a_face_repeated_in_the_input_changes_nothing(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Aggregation is a union with a minimum: a repeated face unions to the same set."""
    face = _face(seed=1)
    repository.answer(face, (_A, 0.2), (_B, 0.4))

    once = await match_faces(session, [face], settings=settings)
    twice = await match_faces(session, [face, face], settings=settings)

    assert twice == once == [Match(user_id=_A, distance=0.2), Match(user_id=_B, distance=0.4)]


# ── The failure this stage does not author ───────────────────────────────────


async def test_an_incompatible_index_propagates_untouched_and_stops_the_loop(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """``IncompatibleVectorError`` travels as itself, and no partial result is returned.

    Stored embeddings exist but none from the configured identity: distances
    against the other encoding's vectors would be numbers that mean nothing, so
    the job fails rather than reporting an empty match list. It is permanent
    (#27) — no redelivery changes which vectors are stored — and the consumer
    classifies it by the type it caught, so wrapping it in this path's
    vocabulary, or catching it per face and continuing, would lose that.
    """
    faces = [_face(seed=seed) for seed in (1, 2, 3)]
    repository.answer(faces[0], (_A, 0.2))
    repository.failure = IncompatibleVectorError("stored embeddings are incompatible")
    repository.fail_on_call = 2

    with pytest.raises(IncompatibleVectorError) as caught:
        await match_faces(session, faces, settings=settings)

    assert caught.value is repository.failure
    assert not isinstance(caught.value, PipelineError)
    assert len(repository.calls) == 2  # the loop stopped; the third face was never asked
