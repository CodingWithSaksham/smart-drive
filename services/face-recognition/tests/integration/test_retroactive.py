"""The retroactive scan against a live PostgreSQL with pgvector.

The database is real because most of what this stage does is the database's: the
order the rows arrive in, the distances it compares against the tolerance, and
the identity the rows are admitted under are all decided in SQL, and a stub that
answered them would be answering its own question. What is left for this module
is what the scan itself decides — that the window grows until the answer is
provably complete, that a photograph's faces collapse to one entry at its best
distance, and that a scan stopped by its own ceiling still says so.

**The plan the probe is served by is deliberately not asserted here**, and the
paragraph on the query's shape in ``indexer/retroactive.py`` records why: the
fixture is small enough that a sequential scan and a sort are genuinely the
cheaper plan at the windows this scan issues, so an assertion on it would pin a
plan the scan never asks for and would flip on a machine with different planner
settings.

**The identity comes from one object, and that is the whole design.** The rows
are written under a settings object's identity triple and the scan queries with
the same object's fields, so the two cannot be written separately and drift —
the idiom ``test_matcher_integration.py`` arrived at the hard way, copied here
rather than re-learned.

**Two scenarios are deliberately large** — three thousand photographs, built in
one statement rather than through the writer, because that is the size at which
the growing window is a claim rather than a restatement of it. The first window
is ``START_K`` = 1000, so a single ``LIMIT`` returns a third of the fixture: the
scenario exists to fail the day the loop is replaced by one query. Two more
scenarios sit on the index path with the sequential scan forced off, and their
fixtures are sized to the *settings* the walk runs under: a thousand faces for
the window ``ef_search`` alone satisfies, and four thousand for the one it
cannot, so that the probe's two settings are each held by a scenario that fails
when it alone is removed.

The recall scenario is stated as a floor rather than as equality. An HNSW index
is approximate by construction and does not promise an exact top-``k``, so what
is asserted is the number of matches a brute-force search finds that the scan
still returns — and it is a number so that a pgvector change which degraded
recall fails here instead of silently dropping photographs.

``tests/conftest.py`` pins ``POSTGRES_DSN`` to the pgvector service in
``docker-compose.test.yml`` and pins no ``FACE_*`` setting, so the identity here
is the service's own defaults — and the module still passes under an exported
``FACE_DETECTION_MODEL`` or ``NUM_JITTERS``, because both sides move together.

**The last test in this module runs the worker rather than the scan**, and it is
the only one that needs a queue or a child process. Everything above calls
``scan_faces`` in this process; what no in-process call can reach is the path
*around* it — a ``scan_request`` read off the job queue by the real dispatcher,
branched before the ledger, answered with one presence per photograph the scan
finds, and acknowledged only once the last of them had left. So the last section
spawns ``python worker.py`` the way ``test_worker_e2e.py`` does, with this
module's fixtures for its surroundings: the schema it was built against, the
tolerance object the photographs were written under, and the two queues it uses
and deletes.
"""

from __future__ import annotations

import asyncio
import logging
import math
import os
import signal
import socket
import sys
import time
from contextlib import asynccontextmanager
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import UUID, uuid4

import aiobotocore.session
import numpy as np
import pytest
from conftest import build_schema_from_scratch, create_queue, drain_queue, queue_depth
from sqlalchemy import func, insert, select, text

from config import Config, config
from database.models import EventFace, UserFaceEmbedding
from database.repositories import replace_event_faces, upsert_embedding
from database.session import create_engine, create_session_factory
from indexer import retroactive
from indexer.retroactive import START_K, scan_faces
from schemas.messages import (
    SCHEMA_VERSION,
    PresenceMessage,
    ScanRequestMessage,
    parse_results_queue_message,
)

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

    ``ANALYZE`` follows the insert because the planner decides on statistics, and
    the shape it picks for a window decides whether that window is exact: a table
    it still believes is tiny is planned as though the limit selected everything,
    which is a property of the fixture's age rather than of the scan.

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


# ── The index path ────────────────────────────────────────────────────────────

# pgvector's HNSW walk returns at most ``hnsw.ef_search`` rows, whatever the
# ``LIMIT`` says — the setting sizes the candidate queue the walk fills, and its
# default is 40. The scan's exit condition reads a short window as "the table is
# exhausted", so on the index path a window of a thousand would come back with
# forty rows and the scan would call that a complete answer.
_EF_SEARCH_DEFAULT = 40


async def test_a_window_far_wider_than_ef_search_comes_back_with_every_row(
    session: AsyncSession, settings: Config
) -> None:
    """Forced onto the index path, a start-sized window returns every row rather than forty of them.

    The cap exists only on the index path, and the planner prefers a sequential
    scan and a sort at this fixture's size — which is why no other scenario here
    has ever exercised it, and why this one turns the sequential scan off for the
    duration of its transaction. Forced, the plan is an index scan of
    ``ix_event_faces_hnsw`` (measured when this was written; a differently tuned
    machine could still pick another index, and this test deliberately asserts no
    plan). What is asserted is the number: a thousand photographs, a window of
    ``START_K`` = 1000, and all thousand back. Without the probe's own settings
    pgvector returns ``_EF_SEARCH_DEFAULT`` rows, the window reads as short, and
    the scan stops there without the warning the ceiling raises.
    """
    photo_ids, _ = await _store_photographs(session, _spread(0.05, 0.34, 1000), settings=settings)
    await session.execute(text("SET LOCAL enable_seqscan = off"))

    found = await scan_faces(session, _QUERY, settings=settings)

    assert len(found) > _EF_SEARCH_DEFAULT
    assert len(found) == 1000
    assert {photo_id for _, photo_id, _ in found} == set(photo_ids)


async def test_a_window_wider_than_ef_search_is_filled_by_the_iterative_walk(
    session: AsyncSession, settings: Config
) -> None:
    """A window past ``ef_search``'s own maximum needs ``iterative_scan``, not a bigger ``ef_search``.

    ``hnsw.ef_search`` is validated to 1..1000, so a window wider than that
    cannot be reached by raising it: the walk has to *continue* past the
    candidate queue it fills, which is what ``hnsw.iterative_scan`` does and what
    this test exists to hold. The scenario above asks for a 1,000-row window
    against a 1,000-row fixture, which is exactly the case ``ef_search`` alone
    satisfies — the two settings are exercised jointly there and either could be
    deleted without it noticing. Here four thousand faces sit inside the
    tolerance, the first window is full of matches, and the loop's second window
    asks for all four thousand: measured with ``iterative_scan`` removed and
    ``ef_search`` kept, that window comes back with the 1,000 candidates
    ``ef_search`` holds, the loop reads the short window as an exhausted table,
    and the scan returns a quarter of the fixture.

    The share asserted is a floor and not the whole fixture, for the reason the
    recall scenario states: an HNSW top-``k`` is approximate, and on the index
    path the walk can stop short of a window it *could* have filled — measured
    on this fixture, 3,991 rows of the 4,000 with the probe's settings, and the
    same 3,991 with the walk's tuple budget and memory both raised far past
    anything this table needs, and again with the window asked for at four times
    the fixture. So the nine rows are the graph's own construction rather than a
    budget, and what a floor separates here is that from the mutation's 1,000.
    """
    photo_ids, _ = await _store_photographs(session, _spread(0.05, 0.34, 4000), settings=settings)
    assert len(photo_ids) > START_K, "ef_search alone can serve every window this fixture needs"
    await session.execute(text("SET LOCAL enable_seqscan = off"))

    found = await scan_faces(session, _QUERY, settings=settings)

    recovered = {photo_id for _, photo_id, _ in found} & set(photo_ids)
    assert len(recovered) >= _RECALL_FLOOR * len(photo_ids), (
        f"the walk filled {len(recovered)} of {len(photo_ids)} faces it could have served, "
        f"which is what a window left to ef_search alone looks like"
    )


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


# ── The worker runs the scan, end to end ──────────────────────────────────────

SERVICE_ROOT = Path(__file__).resolve().parents[2]

# LocalStack's endpoint, in the shape every integration module that owns a queue
# uses it. The credentials are sentinels: LocalStack accepts anything, and
# reading the developer's real ones would make this suite depend on their shell.
_ENDPOINT = "http://localhost:4566"
_AWS_KWARGS = {
    "region_name": "us-east-1",
    "endpoint_url": _ENDPOINT,
    "aws_access_key_id": "test",
    "aws_secret_access_key": "test",
}

# The visibility window the queue and the child are both given. It has to
# outlast the scan by a margin, or the message could be redelivered while the
# worker is still inside its first delivery — and nothing in this test waits for
# the window to expire, so its length costs nothing.
_VISIBILITY_SECONDS = 60

# Bounds on waiting, generous for the reason ``test_worker_e2e.py``'s are: they
# exist to fail work that has stopped happening rather than to measure the
# machine. The child loads dlib before its first poll — ~1.5 s on the machine
# this was written on — and the scan itself is one indexed query.
_WORKER_TIMEOUT = 45.0
_QUEUE_TIMEOUT = 45.0
_QUEUE_POLL_SECONDS = 0.05


@dataclass(frozen=True)
class Queues:
    """The job queue and the results queue one test's worker is pointed at."""

    jobs: str
    results: str


@pytest.fixture
async def sqs() -> AsyncIterator[Any]:
    """LocalStack's SQS client, made and closed inside the test's own event loop.

    No S3 client: a scan fetches no object. The photographs' bytes were decoded
    once, at ingest, and what this path reads is the vectors that survived —
    which is the whole reason the feature exists.
    """
    session = aiobotocore.session.get_session()
    async with session.create_client("sqs", **_AWS_KWARGS) as client:
        yield client


@pytest.fixture
async def queues(sqs: Any) -> AsyncIterator[Queues]:
    """A job queue and a results queue, created for this test alone and deleted after.

    Unique names and a teardown delete, because LocalStack's volume outlives a
    run: a queue left behind with a different visibility timeout would make this
    suite depend on what a previous one configured.
    """
    name = f"retroactive-{uuid4().hex[:12]}"
    created = Queues(
        jobs=await create_queue(
            sqs, name, attributes={"VisibilityTimeout": str(_VISIBILITY_SECONDS)}
        ),
        results=await create_queue(sqs, f"{name}-results"),
    )
    yield created
    for url in (created.jobs, created.results):
        await sqs.delete_queue(QueueUrl=url)


@dataclass
class Worker:
    """A ``python worker.py`` this test started, and the log it wrote."""

    process: asyncio.subprocess.Process
    log_path: Path

    def stop(self) -> None:
        """Ask the process to stop, the way a supervisor does."""
        self.process.send_signal(signal.SIGTERM)

    async def wait(self, *, timeout: float = _WORKER_TIMEOUT) -> int:
        """The process's exit code, or a failure naming what it logged instead."""
        try:
            return await asyncio.wait_for(self.process.wait(), timeout)
        except TimeoutError:
            pytest.fail(f"the worker did not exit within {timeout:.0f}s\n{self.log()}")

    def log(self) -> str:
        """Everything the process wrote, stderr included, oldest first."""
        return self.log_path.read_text(encoding="utf-8", errors="replace")[-4000:]


def _free_port() -> int:
    """A port nothing is bound to, asked of the kernel.

    Handed to the child as its metrics port, whose deployment default is 9100:
    two runs of this suite on one host — a developer's beside CI's — both spawn
    this worker, and the second to bind logs a CRITICAL and serves no metrics. A
    port that will not bind does not stop the worker, so the loser of the race is
    tolerated rather than a failure; this is how the race is avoided.
    """
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as probe:
        probe.bind(("", 0))
        return int(probe.getsockname()[1])


def _worker_env(queues: Queues, settings: Config) -> dict[str, str]:
    """The child's environment: this test's queues, LocalStack, and the identity both sides share.

    Built from this process's own environment, so everything ``tests/conftest.py``
    pinned — the DSN, the endpoint, the allow-list — is what the child runs with,
    and overridden only where this test owns the value. The two overrides drawn
    from ``settings`` are the discipline this module's identity paragraph states:
    the registration, the stored faces and the scanning worker read one object, so
    an ambient ``NUM_JITTERS`` or tolerance in the developer's shell cannot put
    the child's triple out of step with the rows — which would turn this test into
    a test of the guard rather than of the scan.
    """
    return {
        **os.environ,
        "SQS_JOB_QUEUE_URL": queues.jobs,
        "SQS_RESULTS_QUEUE_URL": queues.results,
        "SQS_ENDPOINT_URL": _ENDPOINT,
        "SQS_REGION": "us-east-1",
        # A short poll: this suite has nothing to gain from a 20-second long poll,
        # and a stop request is only noticed between polls.
        "SQS_WAIT_TIME_SECONDS": "1",
        "SQS_VISIBILITY_TIMEOUT_SECONDS": str(_VISIBILITY_SECONDS),
        # SQS credentials come from botocore's standard chain — the configuration
        # carries an endpoint and a region and no key pair.
        "AWS_ACCESS_KEY_ID": "test",
        "AWS_SECRET_ACCESS_KEY": "test",
        "AWS_DEFAULT_REGION": "us-east-1",
        "RETROACTIVE_MAX_DISTANCE": str(settings.retroactive_max_distance),
        "NUM_JITTERS": str(settings.num_jitters),
        "WORKER_METRICS_PORT": str(_free_port()),
        "PYTHONUNBUFFERED": "1",
    }


@asynccontextmanager
async def _worker_process(
    queues: Queues, tmp_path: Path, settings: Config
) -> AsyncIterator[Worker]:
    """``python worker.py`` in the service directory, configured by its environment.

    The child ``test_worker_e2e.py`` runs, and the reasoning there applies here
    unchanged: a log file rather than a pipe (nothing drains a pipe here, and a
    child that wrote more than the buffer holds would block instead of exiting),
    an unconditional teardown so a failing test leaves no worker polling behind
    it, and every collaborator the real one — the environment is what points it
    at this test's queues.
    """
    log_path = tmp_path / "scan-worker.log"
    handle = log_path.open("wb")

    process = await asyncio.create_subprocess_exec(
        sys.executable,
        "worker.py",
        cwd=SERVICE_ROOT,
        env=_worker_env(queues, settings),
        stdout=handle,
        stderr=asyncio.subprocess.STDOUT,
    )
    try:
        yield Worker(process=process, log_path=log_path)
    finally:
        if process.returncode is None:
            process.send_signal(signal.SIGTERM)
            try:
                await asyncio.wait_for(process.wait(), timeout=15.0)
            except TimeoutError:
                process.kill()
                await process.wait()
        handle.close()


# ── Driving the worker ────────────────────────────────────────────────────────


async def _register(session: AsyncSession, user_id: UUID, settings: Config) -> None:
    """Register ``user_id`` with the query vector, the way the API's signup writes one.

    ``upsert_embedding`` is the app's own write — the flow in ``api/signup.py``
    calls it with exactly these three identity arguments and nothing else — and
    the HTTP path around it is ``test_signup.py``'s subject. What a scan needs
    from a registration is the row: a vector and the triple it was produced
    under, both read from one settings object so they cannot drift apart.
    """
    await upsert_embedding(
        session,
        user_id,
        _QUERY,
        model_name=settings.face_model_name,
        model_version=settings.face_model_version,
        preprocessing_version=settings.recorded_preprocessing_version,
    )


async def _counts(session: AsyncSession) -> tuple[int, int]:
    """``(registered users, stored faces)`` — the two tables a scan only reads."""
    users = await session.scalar(select(func.count()).select_from(UserFaceEmbedding))
    faces = await session.scalar(select(func.count()).select_from(EventFace))
    return int(users or 0), int(faces or 0)


async def _send(sqs: Any, queue: str, body: str) -> None:
    """Put ``body`` on ``queue``, as the API's producer will."""
    await sqs.send_message(QueueUrl=queue, MessageBody=body)


async def _take_presences(sqs: Any, queue: str) -> list[PresenceMessage]:
    """Every message on ``queue``, taken off it and read back through the contract as presences.

    **Consuming rather than sampling, and that is the whole point.** A plain
    receive hides what it returns for the queue's visibility window and answers
    with one batch, so a caller that read a single message and then asked whether
    anything else had arrived would be asking a queue that was still holding it:
    the second presence of a scan lands in the same batch as the first on a
    machine this fast, and the read after it comes back empty for reasons that
    have nothing to do with what was published. Here every receive is
    ``VisibilityTimeout=0`` and every message is then deleted by its receipt
    handle, so an iteration removes what it read: the loop ends at a genuinely
    empty queue, and a message the worker published twice is two entries rather
    than one.

    Each body is parsed as a ``PresenceMessage`` rather than merely decoded, so a
    scan that published a *result* for a registration — the one substitution that
    would still ride this queue — fails here instead of passing as a presence.
    """
    taken: list[PresenceMessage] = []
    while True:
        batch = await drain_queue(sqs, queue, VisibilityTimeout=0)
        if not batch:
            return taken
        for message in batch:
            presence = parse_results_queue_message(message["Body"])
            assert isinstance(presence, PresenceMessage), (
                f"a scan published a {type(presence).__name__}"
            )
            taken.append(presence)
            await sqs.delete_message(QueueUrl=queue, ReceiptHandle=message["ReceiptHandle"])


async def _presences_published(
    sqs: Any, queues: Queues, worker: Worker, *, timeout: float = _QUEUE_TIMEOUT
) -> list[PresenceMessage]:
    """Every presence the worker publishes for the request in flight, waited for and taken whole.

    Polling, because the child takes seconds to load the model before its first
    poll, and it continues until the request has been *acknowledged* — the delete
    that follows the last publish — so what is in hand when this returns is
    everything that request produced rather than whichever presence arrived
    first. The job queue's two counts are what says so: they separate waiting
    from received-and-unacknowledged from gone, and ``(0, 0)`` after a presence
    has already been taken cannot be "nothing was sent yet", because a presence
    proves the worker had the message.

    The request this drives always finds a photograph, which is what makes the
    first presence taken that proof. A worker that never acknowledges fails here
    with its log rather than being asserted against mid-flight.
    """
    taken: list[PresenceMessage] = []
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        taken += await _take_presences(sqs, queues.results)
        if taken and await queue_depth(sqs, queues.jobs) == (0, 0):
            # Whatever landed between the take above and the acknowledgement,
            # which is the last thing the scan does.
            taken += await _take_presences(sqs, queues.results)
            return taken
        await asyncio.sleep(_QUEUE_POLL_SECONDS)
    pytest.fail(
        f"the worker did not acknowledge the scan request within {timeout:.0f}s\n{worker.log()}"
    )


def _finding(presence: PresenceMessage) -> tuple[str, str, UUID]:
    """The photograph and the user a presence names — the pair a replay has to repeat."""
    return presence.event_id, presence.photo_id, presence.user_id


# ── The end-to-end path ───────────────────────────────────────────────────────


async def test_the_worker_scans_for_a_new_user_and_replaying_the_request_is_the_same_finding(
    sqs: Any,
    queues: Queues,
    session: AsyncSession,
    settings: Config,
    tmp_path: Path,
) -> None:
    """From a stored event face to a presence, through the message, the process and the queue.

    The path this covers is the one no in-process call can: the API's
    ``scan_request`` read off the job queue by the real dispatcher, branched
    before the ledger (a request with no ``job_key`` never reaches
    ``processed_jobs``), answered by the real scan over PostgreSQL's vectors, and
    turned into a presence this test reads back out of LocalStack through
    ``schemas.messages`` — the reader a peer would use.

    Three rows carry the meaning. The registered user's vector *is* the first
    photograph's stored face, so the match distance is near zero rather than
    merely inside the tolerance: a worker that scanned the wrong vector, or a
    different identity, could still land under a loose tolerance and would fail
    on the distance. The second photograph's face is past the tolerance, so a
    scan that returned everything would publish a presence for it too, and the
    set taken below — the whole queue, consumed at the acknowledgement, not the
    first batch a receive happened to return — would hold two findings instead of
    one. And the third row is the registration itself, written by the app's own
    repository call under the settings the child is handed.

    **The replay is the second half.** The same body is delivered again — which
    is what a redelivery after a failed delete is, and what a re-run of the
    request amounts to — and the same single finding comes back: the same event,
    the same photograph, the same user, at the same distance, and no second
    presence for it. That is the idempotence this service can show, because a
    scan writes nothing here: it re-publishes the same row, and the upsert that
    makes a repeated presence one match is Events'. The row counts before and
    after prove the half that *is* this service's — two scans, one photo, one
    registration, nothing added.
    """
    user_id = uuid4()
    event_id, photo_id = str(uuid4()), str(uuid4())
    await _store_photograph(session, photo_id, [_IDENTICAL], event_id=event_id, settings=settings)
    await _store_photograph(session, str(uuid4()), [_OPPOSITE], settings=settings)
    await _register(session, user_id, settings)
    before = await _counts(session)

    request = ScanRequestMessage(
        message_type="scan_request",
        schema_version=SCHEMA_VERSION,
        user_id=user_id,
        requested_at=int(time.time()),
    ).model_dump_json()

    async with _worker_process(queues, tmp_path, settings) as worker:
        await _send(sqs, queues.jobs, request)
        first = await _presences_published(sqs, queues, worker)
        # The acknowledgement, from outside: the worker deleted the request after
        # its last publish, so the job queue is in neither count.
        assert await queue_depth(sqs, queues.jobs) == (0, 0), worker.log()
        assert [_finding(presence) for presence in first] == [(event_id, photo_id, user_id)], (
            "one photograph holds this user and one is past the tolerance"
        )
        assert first[0].distance < 0.05, (
            f"the same face should be a near-exact hit: {first[0].distance}"
        )

        await _send(sqs, queues.jobs, request)
        second = await _presences_published(sqs, queues, worker)
        assert await queue_depth(sqs, queues.jobs) == (0, 0), worker.log()
        assert [_finding(presence) for presence in second] == [_finding(first[0])], (
            "the replay publishes the same single finding"
        )
        assert second[0].distance == pytest.approx(first[0].distance)

        worker.stop()
        assert await worker.wait() == 0, worker.log()

    assert await _counts(session) == before, "a scan reads both tables and writes neither"
