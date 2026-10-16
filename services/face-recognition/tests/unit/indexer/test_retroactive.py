"""Unit tests for the retroactive scan in ``indexer/retroactive``.

The repository function is stubbed, so nothing here reaches a database: the tests
decide what each window of the probe answers, and what is under test is what the
scan does with those answers — which window it asks for next, when it stops, how
a window's rows become the answer, and what it says when the ceiling stops it
early.

The probe itself — the identity filter, the ordering and the ``LIMIT`` — belongs
to ``nearest_event_faces``, and was tested against real pgvector in
``tests/integration/test_repositories.py``. The growth, the tolerance applied
above it and the ceiling are this module's; ``tests/integration/test_retroactive.py``
states the same properties against the real index.
"""

from __future__ import annotations

import inspect
import logging
from dataclasses import dataclass, field
from itertools import permutations
from typing import Any

import numpy as np
import pytest

from config import Config, config
from indexer import retroactive
from indexer.inference import EMBEDDING_DIM
from indexer.retroactive import GROWTH, START_K, scan_faces

pytestmark = pytest.mark.unit


# ── Fixtures and doubles ──────────────────────────────────────────────────────


def _vector(seed: int = 1) -> np.ndarray:
    """A distinct unit vector shaped like the engine's own output."""
    vector = np.random.RandomState(seed).randn(EMBEDDING_DIM)
    return (vector / np.linalg.norm(vector)).astype(np.float32)


def _inside(count: int, *, distance: float = 0.10) -> list[tuple[str, str, float]]:
    """``count`` rows from distinct photographs, every one of them at ``distance``."""
    return [(f"evt-{index}", f"photo-{index}", distance) for index in range(count)]


@dataclass(frozen=True)
class RecordedCall:
    """One call to ``nearest_event_faces``, exactly as the scan made it.

    The embedding is excluded from the generated ``__eq__`` and ``__repr__``, the
    way ``DetectedFace`` excludes its own: comparing arrays with ``==`` answers
    with an array rather than a bool, and a failure message that dumps 128 floats
    buries the assertion it is reporting. Tests read it attribute by attribute
    instead.
    """

    session: Any
    embedding: Any = field(repr=False, compare=False)
    model_name: str
    model_version: str
    preprocessing_version: str
    k: int


class StubRepository:
    """``nearest_event_faces`` with its answers decided by the test.

    The answers are a queue consumed one per call rather than a mapping keyed by
    the window, because what this stage decides is the *sequence* of windows it
    asks for: one embedding is probed again and again with a growing ``k``, and an
    answer keyed by ``k`` would hand a loop that never grew its window the same
    rows for ever instead of failing. A call the test did not answer is an empty
    window, which ends the scan on its own terms.
    """

    def __init__(self) -> None:
        self.answers: list[list[tuple[str, str, float]]] = []
        self.calls: list[RecordedCall] = []

    def answer(self, *rows: tuple[str, str, float]) -> None:
        """The rows the next probe returns, nearest first, as the repository returns them."""
        self.answers.append(list(rows))

    async def nearest_event_faces(
        self,
        session: Any,
        embedding: Any,
        *,
        model_name: str,
        model_version: str,
        preprocessing_version: str,
        k: int,
    ) -> list[tuple[str, str, float]]:
        self.calls.append(
            RecordedCall(
                session=session,
                embedding=embedding,
                model_name=model_name,
                model_version=model_version,
                preprocessing_version=preprocessing_version,
                k=k,
            )
        )
        return self.answers.pop(0) if self.answers else []


@pytest.fixture
def repository(monkeypatch: pytest.MonkeyPatch) -> StubRepository:
    """The stub, installed where the scan imported the name to.

    The scan imported the repository function into its own module, so the fixture
    patches that name rather than handing a double to the scan: the stage's inputs
    stay the two the brief names — the session and the settings — and a seam that
    existed only for tests would be a third.
    """
    stub = StubRepository()
    monkeypatch.setattr(retroactive, "nearest_event_faces", stub.nearest_event_faces)
    return stub


@pytest.fixture
def settings() -> Config:
    """The deployment's settings, with values this test chose.

    ``config`` as built from ``tests/conftest.py`` carries the tolerance this
    suite pins and the probes ceiling, and the model identity is the dlib triple,
    so a stage that hard-coded any of those would pass a test that reused them.
    Every field this stage reads is set to a value the module could not have known
    instead, and the ceiling is not the code's default.
    """
    return config.model_copy(
        update={
            "retroactive_max_distance": 0.42,
            "retroactive_max_probes": 4_000,
            "face_model_name": "test-model",
            "face_model_version": "9.9",
            "face_preprocessing_version": "7.7",
        }
    )


@pytest.fixture
def session() -> Any:
    """A stand-in for the worker's session: the stub never uses it."""
    return object()


# ── One probe, and when it is the last one ────────────────────────────────────


async def test_a_window_that_comes_back_short_ends_the_scan_in_one_probe(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Fewer rows than the window asked for means the table is exhausted.

    The probe returned everything there is, so there is nothing a wider window
    could add: the rows inside the tolerance are the whole answer, and the scan
    does not ask a second time.
    """
    repository.answer(("evt-1", "photo-1", 0.10), ("evt-2", "photo-2", 0.20))

    found = await scan_faces(session, _vector(), settings=settings)

    assert found == [("evt-1", "photo-1", 0.10), ("evt-2", "photo-2", 0.20)]
    assert [call.k for call in repository.calls] == [START_K]


async def test_a_full_window_whose_last_distance_is_past_the_tolerance_ends_the_scan(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """A full window is not the table exhausted — but it can still prove the answer complete.

    Rows arrive nearest first, so a k-th row past the tolerance means every row
    past this window is farther still: everything the tolerance admits is already
    in hand. The scan stops without widening, and what it returns is that
    everything inside — the rows past the tolerance are not matches, whatever the
    window size would have been.
    """
    inside = _inside(START_K - 1)
    repository.answer(*inside, ("evt-last", "photo-last", 0.99))

    found = await scan_faces(session, _vector(), settings=settings)

    assert set(found) == set(inside)
    assert [call.k for call in repository.calls] == [START_K]


async def test_the_window_grows_when_it_is_full_and_every_row_is_inside(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Exactly ``k`` rows, all of them matches: the answer is not final, so ``k`` grows.

    This is the loop's whole reason for existing. A full window inside the
    tolerance means there may be more matches past it, and the next probe asks
    for ``GROWTH`` times as many rows — one window at a fixed size would be the
    systematic truncation the design note rules out. Both windows' rows are in
    the answer: the second window is not the answer, it is more of it.
    """
    first = _inside(START_K)
    repository.answer(*first)
    repository.answer(("evt-a", "photo-a", 0.20))

    found = await scan_faces(session, _vector(), settings=settings)

    assert [call.k for call in repository.calls] == [START_K, START_K * GROWTH]
    assert set(found) == {*first, ("evt-a", "photo-a", 0.20)}
    assert found[-1] == ("evt-a", "photo-a", 0.20)  # ordered, so the worse match is last


async def test_a_row_a_wider_window_omits_is_still_in_the_answer(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Each window's rows are merged into the answer, so a wider window cannot lose a photograph.

    An HNSW top-``k`` is approximate and is not monotone in ``k``: a row the
    narrow window returned can be missing from the wider one, and the exit
    condition is read from that wider window, so an answer rebuilt from it would
    lose a photograph the scan had already found while still reporting itself
    complete. The photograph the second window omits here is exactly that row.
    """
    first = _inside(START_K)
    omitted = first[-1]
    repository.answer(*first)
    repository.answer(*first[:-1])  # the wider window, short of k, missing the last row

    found = await scan_faces(session, _vector(), settings=settings)

    assert [call.k for call in repository.calls] == [START_K, START_K * GROWTH]
    assert omitted in found
    assert len(found) == START_K  # every photograph, including the one only window one returned


async def test_a_short_window_whose_rows_all_match_is_warned_about(
    session: Any, settings: Config, repository: StubRepository, caplog: pytest.LogCaptureFixture
) -> None:
    """A window short of ``k`` with its farthest row still inside the tolerance says so.

    Fewer rows than the window asked for is the scan's evidence that the table
    holds no more faces of this identity — and it is also what pgvector's walk
    returns when its own resource budget stops it early, which the scan cannot
    tell apart from exhaustion: the walk reports rows, not how far it looked.
    When every row in hand is a match, the short window is the only reason the
    loop stopped, so the answer may be missing photographs and the log has to say
    so. The rows come back regardless.
    """
    rows = [("evt-1", "photo-1", 0.10), ("evt-2", "photo-2", 0.20)]
    repository.answer(*rows)

    with caplog.at_level(logging.WARNING):
        found = await scan_faces(session, _vector(), settings=settings)

    assert found == rows
    (record,) = [r for r in caplog.records if r.name == retroactive.__name__]
    assert record.levelno == logging.WARNING
    assert str(START_K) in record.getMessage()
    assert "max_scan_tuples" in record.getMessage()


async def test_a_short_window_whose_farthest_row_is_past_the_tolerance_stays_quiet(
    session: Any, settings: Config, repository: StubRepository, caplog: pytest.LogCaptureFixture
) -> None:
    """A short window that ends past the tolerance is not ambiguous, so nothing is logged.

    The loop stops for a reason the answer does not turn on: rows past this
    window are farther still, so nothing inside the tolerance can be missing
    whatever stopped the walk. Warning there would fire for every user who
    matches part of a small album — the noise that makes a real warning
    unreadable.
    """
    repository.answer(("evt-1", "photo-1", 0.10), ("evt-2", "photo-2", 0.99))

    with caplog.at_level(logging.WARNING):
        found = await scan_faces(session, _vector(), settings=settings)

    assert found == [("evt-1", "photo-1", 0.10)]
    assert [r for r in caplog.records if r.name == retroactive.__name__] == []


async def test_the_ceiling_returns_what_it_has_and_warns_rather_than_stopping_quietly(
    session: Any, repository: StubRepository, caplog: pytest.LogCaptureFixture
) -> None:
    """A scan stopped by its own ceiling says so, and says which setting stopped it.

    A silent early exit is the same class of failure as a fixed ``LIMIT``: the
    answer is short and nothing distinguishes it from a complete one, so whoever
    reads a result later cannot tell that photographs are missing. The warning
    names the setting that would raise the ceiling, the window reached and how
    many photographs are in hand; the rows come back regardless, because a
    partial answer with an explanation is worth more than none.
    """
    settings = config.model_copy(
        update={"retroactive_max_distance": 0.42, "retroactive_max_probes": START_K}
    )
    window = _inside(START_K)
    repository.answer(*window)

    with caplog.at_level(logging.WARNING):
        found = await scan_faces(session, _vector(), settings=settings)

    assert set(found) == set(window)
    assert [call.k for call in repository.calls] == [START_K]
    (record,) = [r for r in caplog.records if r.name == retroactive.__name__]
    assert record.levelno == logging.WARNING
    assert "retroactive_max_probes" in record.getMessage()
    assert "incomplete" in record.getMessage()
    assert str(START_K) in record.getMessage()


async def test_the_window_never_exceeds_the_configured_ceiling(
    session: Any, repository: StubRepository
) -> None:
    """The grown window is clamped to the ceiling, so the largest probe is the ceiling itself.

    The loop checks the ceiling *before* growing and would otherwise multiply
    right past it: a ceiling of 1500 would issue a 4000-row window before
    noticing it had crossed, and the shipped default would issue a 1,024,000-row
    one. What is asserted is the sequence of windows the scan actually asks for.
    """
    settings = config.model_copy(
        update={"retroactive_max_distance": 0.42, "retroactive_max_probes": 1_500}
    )
    repository.answer(*_inside(START_K))
    repository.answer(("evt-a", "photo-a", 0.20))

    found = await scan_faces(session, _vector(), settings=settings)

    assert [call.k for call in repository.calls] == [START_K, 1_500]
    assert found[-1] == ("evt-a", "photo-a", 0.20)


async def test_a_ceiling_below_the_starting_window_is_the_first_window(
    session: Any, repository: StubRepository, caplog: pytest.LogCaptureFixture
) -> None:
    """A ceiling under ``START_K`` starts the scan at the ceiling, not four windows later.

    Without the clamp the first probe would ask for ``START_K`` rows and the
    ceiling would only be noticed afterwards, so the bound would not bound the
    first query at all — and the answer would come back marked incomplete, which
    is the warning's job, at a size nobody configured.
    """
    settings = config.model_copy(
        update={"retroactive_max_distance": 0.42, "retroactive_max_probes": 250}
    )
    repository.answer(*_inside(250))

    with caplog.at_level(logging.WARNING):
        found = await scan_faces(session, _vector(), settings=settings)

    assert [call.k for call in repository.calls] == [250]
    assert len(found) == 250


# ── What each window's rows become ────────────────────────────────────────────


async def test_the_tolerance_is_applied_here_rather_than_in_the_query(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """The probe returns rows past the tolerance and this stage is what drops them.

    ``nearest_event_faces`` filters by the identity triple and by nothing else —
    a range predicate on the embedding is measured to forgo the index — so the
    tolerance is a decision made here, in Python, over rows the database was not
    asked to pre-filter. The boundary is inclusive, matching the ``<=`` the
    probe's own callers apply: a face exactly at the configured distance is a
    match.
    """
    repository.answer(
        ("evt-inside", "photo-inside", 0.10),
        ("evt-boundary", "photo-boundary", settings.retroactive_max_distance),
        ("evt-outside", "photo-outside", 0.4201),
    )

    found = await scan_faces(session, _vector(), settings=settings)

    assert [photo_id for _, photo_id, _ in found] == ["photo-inside", "photo-boundary"]


@pytest.mark.parametrize(
    "rows",
    [
        (("evt-1", "photo-1", 0.35), ("evt-1", "photo-1", 0.0), ("evt-2", "photo-2", 0.20)),
        (("evt-1", "photo-1", 0.0), ("evt-1", "photo-1", 0.35), ("evt-2", "photo-2", 0.20)),
    ],
    ids=["best-last", "best-first"],
)
async def test_a_photograph_with_several_matching_faces_is_one_entry_at_its_best_distance(
    rows: tuple[tuple[str, str, float], ...],
    session: Any,
    settings: Config,
    repository: StubRepository,
) -> None:
    """A window answers per face, and a photograph is one entry at its smallest distance.

    The probe returns one row per stored face, so a photograph with three faces
    that resemble the same user contributes three rows for the same
    ``(event_id, photo_id)``. Left uncollapsed, whatever publishes these would
    publish several presences for one photograph and its distance would be
    whichever row arrived last rather than the best one — so the collapse is the
    probe's answer turned into the answer the downstream task needs, exactly as
    ``indexer/matching.py`` collapses a photo's faces per user.

    ``0.0`` is the best distance there is and the only falsy one, so it is what
    the two orders here turn on: a collapse that read a perfect match as "no
    distance yet" would let the worse face replace it.
    """
    repository.answer(*rows)

    found = await scan_faces(session, _vector(), settings=settings)

    assert found == [("evt-1", "photo-1", 0.0), ("evt-2", "photo-2", 0.20)]


async def test_the_collapsed_answer_is_ordered_from_the_best_distance_anyway(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """Every window order produces the same answer, and the answer is ordered by distance.

    The rows are handed over in every order the probe could have produced them in
    (it sorts by distance, but a tie between two photographs is the database's to
    order), and the collapsed answer is the same list every time: ordered by
    distance, with the photograph's own ids as the tiebreak, so a tie does not
    make the answer depend on the order the rows arrived in.
    """
    rows = [
        ("evt-b", "photo-b", 0.30),
        ("evt-a", "photo-a", 0.30),
        ("evt-c", "photo-c", 0.10),
    ]
    expected = [
        ("evt-c", "photo-c", 0.10),
        ("evt-a", "photo-a", 0.30),
        ("evt-b", "photo-b", 0.30),
    ]

    for order in permutations(rows):
        repository.answers.clear()
        repository.answer(*order)

        assert await scan_faces(session, _vector(), settings=settings) == expected


# ── The values the query is asked with ────────────────────────────────────────


async def test_the_query_carries_the_configured_identity_and_the_derived_version(
    session: Any, settings: Config, repository: StubRepository
) -> None:
    """The triple the stored faces are filtered by comes from the settings and nowhere else.

    The values asserted are the fixture's own, not the dlib triple ``config``
    carries by default: a stage that hard-coded the defaults would rank a
    registration against faces from an encoding the deployment did not ask for,
    and a test reusing the defaults would not notice. The preprocessing version
    is the *derived* one — the configured base with the detector and the jitter
    count composed onto it — so a stage that asked for the raw base would query
    an identity no ingest writes.
    """
    embedding = _vector()

    await scan_faces(session, embedding, settings=settings)

    (call,) = repository.calls
    assert call.session is session
    assert np.array_equal(call.embedding, embedding)
    assert call.model_name == settings.face_model_name == "test-model"
    assert call.model_version == settings.face_model_version == "9.9"
    assert call.preprocessing_version == settings.recorded_preprocessing_version
    assert call.preprocessing_version == "7.7+det=hog+jit=1"
    assert call.k == START_K


def test_settings_is_required_with_no_default() -> None:
    """There is no tolerance to fall back on: a call without settings is a TypeError.

    The tolerance and the ceiling live in the deployment's settings alone; a
    default on this parameter would be a product decision smuggled into the
    module, which is the same reason ``Config`` requires the tolerance with no
    default. The two positional parameters are the session and the embedding, and
    nothing else may be passed.
    """
    parameters = inspect.signature(scan_faces).parameters

    assert parameters["session"].kind is inspect.Parameter.POSITIONAL_OR_KEYWORD
    assert parameters["embedding"].kind is inspect.Parameter.POSITIONAL_OR_KEYWORD
    assert parameters["settings"].kind is inspect.Parameter.KEYWORD_ONLY
    assert parameters["settings"].default is inspect.Parameter.empty
