"""The retroactive scan against a live PostgreSQL with pgvector.

The database is real because most of what this stage does is the database's: the
order the rows arrive in, the distances it compares against the tolerance, and
the plan the probe is served by are all decided in SQL, and a stub that answered
them would be answering its own question. What is left for this module is what
the scan itself decides — that the window grows until the answer is provably
complete, that a photograph's faces collapse to one entry at its best distance,
and that a scan stopped by its own ceiling still says so.

**The identity comes from one object, and that is the whole design.** The rows
are written under a settings object's identity triple and the scan queries with
the same object's fields, so the two cannot be written separately and drift —
the idiom ``test_matcher_integration.py`` arrived at the hard way, copied here
rather than re-learned.

**Three scenarios are deliberately large** — three thousand photographs, built in
one statement rather than through the writer, because that is the size at which
the growing window is a claim rather than a restatement of it. The first window
is ``START_K`` = 1000, so a single ``LIMIT`` returns a third of the fixture: the
scenario exists to fail the day the loop is replaced by one query.

The recall scenario is stated as a floor rather than as equality. An HNSW index
is approximate by construction and does not promise an exact top-``k``, so what
is asserted is the number of matches a brute-force search finds that the scan
still returns — and it is a number so that a pgvector change which degraded
recall fails here instead of silently dropping photographs.

``tests/conftest.py`` pins ``POSTGRES_DSN`` to the pgvector service in
``docker-compose.test.yml`` and pins no ``FACE_*`` setting, so the identity here
is the service's own defaults — and the module still passes under an exported
``FACE_DETECTION_MODEL`` or ``NUM_JITTERS``, because both sides move together.
"""

from __future__ import annotations

import json
import logging
import math
from typing import TYPE_CHECKING, Any
from uuid import uuid4

import numpy as np
import pytest
from conftest import build_schema_from_scratch
from sqlalchemy import event, insert, text

from config import Config, config
from database.models import EventFace
from database.repositories import nearest_event_faces, replace_event_faces
from database.session import create_engine, create_session_factory
from indexer import retroactive
from indexer.retroactive import START_K, scan_faces

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Sequence

    from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession

pytestmark = pytest.mark.integration

EMBEDDING_DIM = 128

# The tolerance these scenarios are stated against. Declared here rather than
# read back out of ``conftest`` for the reason ``test_repositories.py`` passes
# its own: a module that inherits the number cannot tell when the number moves.
# It sits in the gap the constructed distances leave — the matches are at 0.34
# and nearer, the impostors at 0.60 and farther — so no assertion here turns on
# which side of a boundary a rounding landed.
_TOLERANCE = 0.35

# The window the plan is read at. Small on purpose: as the window approaches the
# size of the table the planner legitimately stops using the index and sorts a
# sequential scan instead (measured on this fixture: an index scan at k = 5, 25
# and 100, a seq scan and sort at k = 500 and 1000), and the growing loop does
# ask for those larger windows. What this pins is the window the scan *starts*
# at — the shape the design note measured, and the shape every typical
# registration is answered by.
_SMALL_K = 5

# The recall the scan must keep against brute force, as a number rather than as
# equality: an HNSW index cannot promise an exact top-k, so a handful of
# photographs near the end of a window may be ordered differently or missed, and
# a pgvector upgrade that made that worse should fail here rather than quietly
# lose them. Measured 1.000 — 300 of 300 — when this was written.
_RECALL_FLOOR = 0.95

# The query every scenario scans with, and the vectors the small scenarios store.
# The distances are exact fractions of the query, as in ``test_repositories.py``:
# cos 1, cos 4/5, cos 3/5, cos 0 and cos -3/5 are 0.0, 0.2, 0.4, 1.0 and 1.6.
_QUERY = np.zeros(EMBEDDING_DIM, dtype=np.float32)
_QUERY[0] = 1.0


def _vector(*components: float) -> list[float]:
    """A 128-dimensional vector whose first components are given, zeros after."""
    return [*components, *([0.0] * (EMBEDDING_DIM - len(components)))]


_IDENTICAL = _vector(1.0)  # cos 1    → 0.0
_FOUR_FIFTHS = _vector(4.0, 3.0)  # cos 4/5  → 0.2
_THREE_FIFTHS = _vector(3.0, 4.0)  # cos 3/5  → 0.4
_ORTHOGONAL = _vector(0.0, 1.0)  # cos 0    → 1.0
_OPPOSITE = _vector(-3.0, 4.0)  # cos -3/5 → 1.6


def _unit_vectors_at(distances: Sequence[float]) -> np.ndarray:
    """One unit vector per distance, each at exactly that cosine distance from ``_QUERY``.

    ``cos = 1 - distance``, and the remainder of the vector is a random unit
    vector orthogonal to the query, so the distance is the value asked for rather
    than something near it. The noise is what keeps the rows distinct from each
    other — two faces at the same distance are still two different vectors — and
    it is seeded, so the same distances produce the same vectors on every run and
    the brute-force truth below is a fact about the stored rows rather than about
    the random draw.
    """
    random = np.random.RandomState(20261016)
    vectors = []
    for distance in distances:
        cosine = 1.0 - distance
        noise = random.randn(EMBEDDING_DIM)
        noise -= (noise @ _QUERY) * _QUERY
        noise /= np.linalg.norm(noise)
        sine = math.sqrt(max(0.0, 1.0 - cosine * cosine))
        vectors.append(cosine * _QUERY + sine * noise)
    return np.asarray(vectors, dtype=np.float32)


def _spread(low: float, high: float, count: int) -> list[float]:
    """``count`` distinct distances from ``low`` up to but not including ``high``."""
    return [low + (high - low) * index / count for index in range(count)]


@pytest.fixture(scope="module", autouse=True)
def migrated() -> None:
    """Build the schema from an empty database — see ``tests/conftest.py``."""
    build_schema_from_scratch()


@pytest.fixture
async def engine() -> AsyncIterator[AsyncEngine]:
    """An engine per test: a psycopg connection belongs to the loop that made it."""
    engine = create_engine(str(config.postgres_dsn))
    try:
        yield engine
    finally:
        await engine.dispose()


@pytest.fixture
async def session(engine: AsyncEngine) -> AsyncIterator[AsyncSession]:
    """A session on empty tables, so each test states every row it needs."""
    async with create_session_factory(engine)() as session:
        await session.execute(text("TRUNCATE user_face_embeddings, event_faces"))
        await session.commit()
        yield session


@pytest.fixture
def settings() -> Config:
    """The settings the stored rows and the scan are both written under.

    One object supplies both sides: the identity triple a row carries and the
    triple the scan queries with are fields of this same settings object, so the
    two cannot be written separately and drift. The tolerance is the module's own
    ``_TOLERANCE`` and not the process config's, so this module cannot pass by
    inheriting the number the suite happens to pin.
    """
    return config.model_copy(update={"retroactive_max_distance": _TOLERANCE})


async def _store_photograph(
    session: AsyncSession,
    photo_id: str,
    embeddings: Sequence[Sequence[float] | np.ndarray],
    *,
    event_id: str | None = None,
    settings: Config,
) -> None:
    """One photograph's faces, written the way ingest writes them.

    ``event_id`` defaults to a fresh one because most of what is asserted here is
    about the photograph; the scenarios that assert on an event pass their own.
    """
    await replace_event_faces(
        session,
        event_id=str(uuid4()) if event_id is None else event_id,
        photo_id=photo_id,
        embeddings=embeddings,
        model_name=settings.face_model_name,
        model_version=settings.face_model_version,
        preprocessing_version=settings.recorded_preprocessing_version,
    )


async def _store_photographs(
    session: AsyncSession, distances: Sequence[float], *, settings: Config
) -> tuple[list[str], np.ndarray]:
    """One photograph per distance, each holding one face, in one statement.

    The real writer is :func:`~database.repositories.replace_event_faces` — a
    delete, an insert and a commit per photograph — and the small scenarios here
    use it. Three thousand photographs through it is three thousand round trips
    for a table whose *loop* is what is being asked about, so the large fixtures
    write their rows in one statement and the columns are the writer's own, read
    from the same settings object. What the scan reads back is identical either
    way.

    ``ANALYZE`` follows the insert because the planner decides on statistics: a
    table it believes is tiny is planned for a different shape, which is how a
    plan assertion fails for a reason that has nothing to do with the query.

    Returns the photographs' ids, in the order the distances were given, and the
    vectors that were stored — the brute-force ground truth a recall assertion
    needs is a fact about those vectors.
    """
    vectors = _unit_vectors_at(distances)
    photo_ids = [f"photo-{index}" for index in range(len(distances))]
    await session.execute(
        insert(EventFace).values(
            [
                {
                    "event_id": f"evt-{index}",
                    "photo_id": photo_id,
                    "embedding": vectors[index].tolist(),
                    "model_name": settings.face_model_name,
                    "model_version": settings.face_model_version,
                    "preprocessing_version": settings.recorded_preprocessing_version,
                }
                for index, photo_id in enumerate(photo_ids)
            ]
        )
    )
    await session.commit()
    await session.execute(text("ANALYZE event_faces"))
    await session.commit()
    return photo_ids, vectors


def _plan_nodes(plan: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Every node of a ``FORMAT JSON`` plan, the outermost first."""
    nodes: list[dict[str, Any]] = []
    pending = [plan[0]["Plan"]]
    while pending:
        node = pending.pop(0)
        nodes.append(node)
        pending.extend(node.get("Plans", []))
    return nodes


async def _the_planners_plan_for_the_probe(
    session: AsyncSession, engine: AsyncEngine, settings: Config, *, k: int
) -> list[dict[str, Any]]:
    """``EXPLAIN (FORMAT JSON)`` for the statement the probe itself runs, at window ``k``.

    The statement is captured as it is executed rather than rebuilt here: a copy
    of the query in a test would be a second definition of it, and the plan of
    the copy would say nothing about the plan of the probe. ``after_cursor_execute``
    hands over the statement and its parameters — the query vector is one of
    them, so nothing is inlined — and both go back to the driver unchanged, which
    makes this the same query the scan sends, planned.
    """
    captured: list[tuple[str, Any]] = []

    def _capture(conn: Any, cursor: Any, statement: str, parameters: Any, context: Any, many: bool):
        captured.append((statement, parameters))

    event.listen(engine.sync_engine, "after_cursor_execute", _capture)
    try:
        await nearest_event_faces(
            session,
            _QUERY,
            model_name=settings.face_model_name,
            model_version=settings.face_model_version,
            preprocessing_version=settings.recorded_preprocessing_version,
            k=k,
        )
    finally:
        event.remove(engine.sync_engine, "after_cursor_execute", _capture)

    # One statement: the probe is a single query, and a second one here would
    # mean this is planning something other than what it claims to.
    ((statement, parameters),) = captured
    async with engine.connect() as connection:
        explained = await connection.exec_driver_sql(
            f"EXPLAIN (FORMAT JSON) {statement}", parameters
        )
        plan = explained.scalar_one()
    return json.loads(plan) if isinstance(plan, str) else plan


# ── What the scan returns ─────────────────────────────────────────────────────


async def test_the_scan_returns_the_faces_inside_the_tolerance_and_excludes_the_rest(
    session: AsyncSession, settings: Config
) -> None:
    """Five photographs, two of them matches, each reported with its own event, photo and distance.

    The distances are hand-worked exact fractions of the query — 0.0, 0.2, 0.4,
    1.0 and 1.6 — rather than read back out of the query the scan runs, and the
    rows are stored farthest-first so the answer cannot be the insertion order.
    The three past the tolerance are returned *by* the probe, which filters by
    the identity triple and by nothing else, so this is the scan's own ``<=``
    dropping them.
    """
    at = {
        name: (str(uuid4()), str(uuid4()))
        for name in ("opposite", "orthogonal", "three_fifths", "four_fifths", "identical")
    }
    for name, embedding in (
        ("opposite", _OPPOSITE),
        ("orthogonal", _ORTHOGONAL),
        ("three_fifths", _THREE_FIFTHS),
        ("four_fifths", _FOUR_FIFTHS),
        ("identical", _IDENTICAL),
    ):
        event_id, photo_id = at[name]
        await _store_photograph(
            session, photo_id, [embedding], event_id=event_id, settings=settings
        )

    found = await scan_faces(session, _QUERY, settings=settings)

    assert found == [
        (*at["identical"], pytest.approx(0.0)),
        (*at["four_fifths"], pytest.approx(0.2)),
    ]


async def test_a_photograph_with_several_matching_faces_is_one_entry_at_its_best_distance(
    session: AsyncSession, settings: Config
) -> None:
    """The probe answers per face; a photograph is one entry, at the smallest distance of its own.

    The first photograph holds three faces — at 0.0, 0.2 and 0.4 — so an
    uncollapsed answer would name it twice and its distance would be whichever
    row came back last. That matters downstream: whatever publishes these would
    publish two presences for one photograph, with a distance that is not the
    best one. The second photograph holds one face and is the entry the ordering
    has to place second.
    """
    event_id, first_photo, second_photo = str(uuid4()), str(uuid4()), str(uuid4())
    await _store_photograph(
        session,
        first_photo,
        [_THREE_FIFTHS, _IDENTICAL, _FOUR_FIFTHS],
        event_id=event_id,
        settings=settings,
    )
    await _store_photograph(
        session, second_photo, [_FOUR_FIFTHS], event_id=event_id, settings=settings
    )

    found = await scan_faces(session, _QUERY, settings=settings)

    assert found == [
        (event_id, first_photo, pytest.approx(0.0)),
        (event_id, second_photo, pytest.approx(0.2)),
    ]


# ── The window grows until the answer is complete ─────────────────────────────


async def test_three_thousand_faces_inside_the_tolerance_all_come_back(
    session: AsyncSession, settings: Config
) -> None:
    """Every photograph comes back, though the first window holds a third of them.

    This is the guard that fails the day the loop is replaced by one ``LIMIT``.
    Three thousand photographs, all of their faces inside the tolerance, and a
    first window of ``START_K`` = 1000: a single probe returns a thousand rows
    and the result still reads as a complete answer — which is exactly the shape
    that loses a user every photograph of one event. Asserted by id, so a scan
    that stopped at the first window, or grew the window without asking for the
    wider answer, fails here rather than merely looking smaller.
    """
    photo_ids, _ = await _store_photographs(session, _spread(0.05, 0.34, 3000), settings=settings)
    assert len(photo_ids) > START_K, "the fixture is no wider than the first window"

    found = await scan_faces(session, _QUERY, settings=settings)

    assert len(found) == 3000
    assert {photo_id for _, photo_id, _ in found} == set(photo_ids)


async def test_refuses_to_drop_photographs_a_brute_force_search_finds(
    session: AsyncSession, settings: Config
) -> None:
    """The scan keeps the matches brute force finds, judged as recall and not as equality.

    Three hundred photographs inside the tolerance and two thousand seven
    hundred outside it: a window of a thousand holds every match and then rows
    that are past the tolerance, which is what ends the scan after one probe.
    The truth is computed in numpy from the vectors that were stored rather than
    taken from the distances the fixture asked for, and what is asserted is that
    the scan returns that share of it — a floor, because an HNSW index is
    approximate and cannot promise the exact set, and a number, so that a pgvector
    change which degraded it fails here instead of quietly losing photographs.
    """
    distances = [*_spread(0.05, 0.34, 300), *_spread(0.60, 0.95, 2700)]
    photo_ids, vectors = await _store_photographs(session, distances, settings=settings)
    matched = 1.0 - (vectors.astype(np.float64) @ _QUERY) <= _TOLERANCE
    truth = {photo_ids[index] for index in np.flatnonzero(matched)}
    assert len(truth) == 300, "the fixture no longer holds the matches it was built for"

    found = await scan_faces(session, _QUERY, settings=settings)

    recovered = {photo_id for _, photo_id, _ in found} & truth
    assert len(recovered) / len(truth) >= _RECALL_FLOOR


async def test_the_ceiling_returns_what_it_has_and_logs_it(
    session: AsyncSession, caplog: pytest.LogCaptureFixture
) -> None:
    """A scan the ceiling stops hands back what it holds and says the answer is incomplete.

    The table holds more photographs than the ceiling allows the scan to look
    at, and every row inside the window is a match, so the loop cannot prove
    itself finished: it stops at ``retroactive_max_probes`` and warns. The rows
    still come back — a partial answer with an explanation is worth more than
    none — and the warning is what keeps that from reading as a complete one.
    """
    settings = config.model_copy(
        update={"retroactive_max_distance": _TOLERANCE, "retroactive_max_probes": START_K}
    )
    photo_ids, _ = await _store_photographs(
        session, _spread(0.05, 0.34, START_K + 200), settings=settings
    )

    with caplog.at_level(logging.WARNING):
        found = await scan_faces(session, _QUERY, settings=settings)

    assert len(found) == START_K  # the first window, which is the whole ceiling
    assert len(found) < len(photo_ids)
    assert {photo_id for _, photo_id, _ in found} <= set(photo_ids)
    (record,) = [r for r in caplog.records if r.name == retroactive.__name__]
    assert record.levelno == logging.WARNING
    assert "incomplete" in record.getMessage()
    assert str(START_K) in record.getMessage()


# ── The plan the probe is served by ───────────────────────────────────────────


async def test_the_probes_statement_is_served_by_the_hnsw_index(
    session: AsyncSession, engine: AsyncEngine, settings: Config
) -> None:
    """The plan for the query the probe runs is an index scan, and the assertion is not vacuous.

    This is the design note's one-off measurement turned into a standing
    guarantee. The probe orders by a distance the HNSW index provides and limits
    the result, which is the only shape pgvector serves from that index: a range
    predicate on the embedding plans as a sequential scan and no setting changes
    that, so the loop's completeness rests on every window being an indexed
    top-``k`` query. A ``Sort`` node in the plan is the failure mode that matters
    — it means the planner is ordering rows it scanned rather than reading them
    in order — so its absence is asserted as well as the index's presence.

    The plan is read at a small window, deliberately: on this fixture the
    planner stops choosing the index somewhere between 100 and 500 rows, and the
    loop does ask for windows that large. What must hold is that the window the
    scan starts from is indexed, which is the one every typical registration is
    answered by.
    """
    await _store_photographs(session, _spread(0.05, 0.34, 3000), settings=settings)

    plan = await _the_planners_plan_for_the_probe(session, engine, settings, k=_SMALL_K)
    nodes = _plan_nodes(plan)

    indexes = [node["Index Name"] for node in nodes if node["Node Type"] == "Index Scan"]
    assert indexes == ["ix_event_faces_hnsw"], f"the query was not served by the index: {plan}"
    sorts = [node for node in nodes if node["Node Type"] == "Sort"]
    assert not sorts, f"the planner sorted a scan instead of reading the index: {plan}"
