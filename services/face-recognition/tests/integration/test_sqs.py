"""The queue consumer against a real SQS (LocalStack) and a real PostgreSQL.

Two things only a running pair of services can answer, and they are the two the
consumer's promises rest on.

**The queue behaviours.** A message is really deleted, really made invisible for
the configured visibility timeout, and really carried to a dead-letter queue once
its receive count passes the redrive policy's maximum. That last one is
measured rather than assumed: SQS delivers a message ``maxReceiveCount`` times —
the last of those with ``ApproximateReceiveCount`` equal to the maximum — and
moves it instead of the next attempt, which is the rule the consumer's "last
delivery" test depends on.

**The ledger's SQL.** ``claim_job`` is one statement, and the property that makes
it worth having — two deliveries cannot both claim the job, a claim older than
the window can be taken again, a terminal row never can — is a property of
PostgreSQL's ``ON CONFLICT`` and its row locks, not of Python. The vectors'
neighbours have their own module; this one only needs the job ledger, so
``processed_jobs`` is what it reads back.

Everything else is doubled, on purpose: dlib is not loaded and object storage is
a stub, because neither is what is under test here. The matching stage is real —
it runs off the schema the migration built — so the consumer's sessions,
session factory and repository calls are exercised as they are in production.

The queues are created by the tests, one set per test and deleted afterwards, so
nothing depends on what a previous run left behind; ``tests/conftest.py`` pins
the connection settings before any of this is imported.
"""

from __future__ import annotations

import asyncio
import json
import time
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import uuid4

import aiobotocore.session
import numpy as np
import pytest
from conftest import build_schema_from_scratch, create_queue, drain_queue, queue_depth
from sqlalchemy import func, select, text
from sqlalchemy.ext.asyncio import AsyncSession

from config import Config, config
from database.models import JobStatus, ProcessedJob
from database.repositories import (
    claim_job,
    existing_job,
    mark_job_completed,
    mark_job_failed,
)
from database.session import create_engine, create_session_factory
from indexer import sqs as indexer_sqs
from indexer.inference import EMBEDDING_DIM, DetectedFace
from indexer.sqs import MAX_MESSAGE_BYTES, JobConsumer
from s3.storage import ObjectNotFound, TransientStorageError
from schemas.messages import (
    SCHEMA_VERSION,
    JobMessage,
    Match,
    ResultMessage,
    parse_results_queue_message,
)

if TYPE_CHECKING:
    from collections.abc import AsyncIterator

    from sqlalchemy.ext.asyncio import AsyncEngine

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]

# LocalStack's endpoint and the path-style queue root. The credentials are
# sentinels: LocalStack accepts anything, and reading the developer's real ones
# would make this suite depend on what their shell happens to hold.
_ENDPOINT = "http://localhost:4566"
_QUEUE_ROOT = f"{_ENDPOINT}/000000000000"
_AWS_KWARGS = {
    "region_name": "us-east-1",
    "endpoint_url": _ENDPOINT,
    "aws_access_key_id": "test",
    "aws_secret_access_key": "test",
}

_EVENT_ID = "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
_PHOTO_ID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"
_JOB_KEY = f"evt:{_EVENT_ID}/photo:{_PHOTO_ID}"
_BUCKET = "smartdrive-event-photos"

# The visibility timeout the tests run with. Short because it is also the
# window after which a claim is presumed abandoned, so a redelivery can be
# provoked in about a second instead of a minute.
_VISIBILITY_SECONDS = 1
_MAX_RECEIVE_COUNT = 2

# The queue's *own* visibility timeout, which the consumer overrides on every
# receive. It is deliberately nowhere near the value the consumer is configured
# with: a consumer that stopped sending its own timeout would otherwise fall
# back to a value that happens to be the right one, and the test that measures
# the window could not tell the two apart. Long enough that no test here waits
# it out.
_QUEUE_DEFAULT_VISIBILITY_SECONDS = 300

# The window the tests that cannot use the module's one second run with. That
# second is the right value when its expiry is the state being *waited for*; it
# is the wrong one wherever the window has to outlast something slower than
# itself, and both of those are races against SQS's timer that a loaded runner
# loses:
#
# * reading a held message. It is invisible only while the window runs and
#   visible again once it has, so a reading that lands a second late reads the
#   opposite and is reported as a product defect.
# * a redelivery meeting work already done. A message that comes back while the
#   job it belongs to is still running either finds the claim fresh (and is left
#   to come back on a timer that may never come) or, worse, finds it stale and
#   runs the photo a second time.
#
# Ten seconds is not a measurement of anything; it is the margin that makes both
# readings deterministic, and it is still short enough that the tests which wait
# the window out do not wait long.
_LONG_VISIBILITY_SECONDS = 10

# The bound every wait in this module runs under. Generous on purpose: a wait
# that ends because the machine was busy must not be possible, so the deadline
# is far past anything the rule under test takes and exists only to fail a rule
# that is actually broken. A loaded runner should make these tests slower, never
# red.
_POLL_TIMEOUT = 60.0

# Enough matches for a result body to pass SQS's 256 KiB cap while the job
# message that produced it stays well inside it. The premise is asserted in the
# test, so this number cannot quietly stop demonstrating anything.
_MATCHES_PAST_THE_CAP = 4_500


def _job_body(**overrides: Any) -> str:
    values: dict[str, Any] = {
        "message_type": "job",
        "schema_version": SCHEMA_VERSION,
        "job_key": _JOB_KEY,
        "event_id": _EVENT_ID,
        "photo_id": _PHOTO_ID,
        "bucket": _BUCKET,
        "object_key": f"events/{_EVENT_ID}/{_PHOTO_ID}.jpg",
        "enqueued_at": 1730000000,
    }
    values.update(overrides)
    return JobMessage(**values).model_dump_json()


@dataclass(frozen=True)
class Queues:
    """The three queues one test runs against."""

    jobs: str
    results: str
    dead_letters: str


class StubStorage:
    """Object storage, doubled: the bytes, or the failure under test."""

    def __init__(self) -> None:
        self.image = b"\xff\xd8\xff\xe0the bytes of a photo"
        self.failure: BaseException | None = None
        self.references: list[str] = []

    async def download_image(self, storage_reference: str) -> bytes:
        self.references.append(storage_reference)
        if self.failure is not None:
            raise self.failure
        return self.image


class StubMatcher:
    """Matching, doubled for the one test that needs a result past SQS's cap."""

    def __init__(self) -> None:
        self.matches: list[Match] = []

    async def __call__(self, session: Any, faces: Any, *, settings: Any) -> list[Match]:
        return list(self.matches)


class StubDetector:
    """Detection, doubled: a synchronous call, as dlib's would be.

    The faces are real :class:`DetectedFace` objects with real vectors, because
    matching is *not* doubled here: the matcher reads each face's ``embedding``
    and queries the index with it, so a placeholder would fail in the matcher
    rather than exercise it.
    """

    def __init__(self, faces: int = 1) -> None:
        self.faces = faces

    def __call__(self, image_bytes: bytes, *, engine: Any, settings: Any) -> list[DetectedFace]:
        return [
            DetectedFace(
                embedding=np.ones(EMBEDDING_DIM, dtype=np.float32),
            )
            for index in range(self.faces)
        ]


# ── The database the ledger lives in ──────────────────────────────────────────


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


@pytest.fixture(autouse=True)
async def empty_schema(engine: AsyncEngine) -> None:
    """Every test starts with an empty ledger, whichever fixture it happens to use.

    Both tables are emptied. A ``processed_jobs`` row left by an earlier test is
    a job this one's delivery would meet as a duplicate and acknowledge instead
    of running; an embedding left by another module would make the matcher's
    index "incompatible" rather than empty. Either way the test would be
    asserting about someone else's data.
    """
    async with create_session_factory(engine)() as session:
        await session.execute(text("TRUNCATE processed_jobs, user_face_embeddings"))
        await session.commit()


@pytest.fixture
async def session(engine: AsyncEngine) -> AsyncIterator[AsyncSession]:
    """A session on the emptied schema, so each test states the rows it needs."""
    async with create_session_factory(engine)() as session:
        yield session


# ── The queues ────────────────────────────────────────────────────────────────


@pytest.fixture
async def sqs() -> AsyncIterator[Any]:
    """A client onto LocalStack, closed when the test ends."""
    session = aiobotocore.session.get_session()
    async with session.create_client("sqs", **_AWS_KWARGS) as client:
        yield client


@pytest.fixture
async def queues(sqs: Any) -> AsyncIterator[Queues]:
    """A job queue with a DLQ, and a results queue, created for this test alone.

    Unique names and a teardown delete: the LocalStack volume survives between
    runs, and a queue left behind with different attributes would make this
    suite depend on what a previous one configured.
    """
    name = f"sqs-consumer-{uuid4().hex[:12]}"
    dead_letters = await create_queue(sqs, f"{name}-dlq")
    arn = (await sqs.get_queue_attributes(QueueUrl=dead_letters, AttributeNames=["QueueArn"]))[
        "Attributes"
    ]["QueueArn"]
    policy = json.dumps({"deadLetterTargetArn": arn, "maxReceiveCount": str(_MAX_RECEIVE_COUNT)})
    jobs = await create_queue(
        sqs,
        name,
        attributes={
            # The queue's own default, deliberately not the value the consumer
            # is configured with: see _QUEUE_DEFAULT_VISIBILITY_SECONDS. The
            # consumer names its own timeout on every receive, so nothing here
            # ever waits this one out.
            "VisibilityTimeout": str(_QUEUE_DEFAULT_VISIBILITY_SECONDS),
            "RedrivePolicy": policy,
        },
    )
    results = await create_queue(sqs, f"{name}-results")

    yield Queues(jobs=jobs, results=results, dead_letters=dead_letters)

    for url in (jobs, results, dead_letters):
        await sqs.delete_queue(QueueUrl=url)


async def _await_message(
    sqs: Any, queue: str, *, timeout: float = _POLL_TIMEOUT
) -> dict[str, Any] | None:
    """The next message to appear on ``queue``, or ``None`` if none does.

    Redrive and visibility expiry are SQS's own timers, so waiting for them is
    the price of asserting on them; the loop is bounded so a broken rule fails
    the test rather than hanging it, and the bound is the generous one
    ``_POLL_TIMEOUT`` describes: it exists to catch a broken rule, not to
    measure the machine it ran on.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        messages = await drain_queue(sqs, queue)
        if messages:
            return messages[0]
        await asyncio.sleep(0.2)
    return None


async def _await_visible(sqs: Any, queue: str, *, timeout: float = _POLL_TIMEOUT) -> None:
    """Wait until a message is visible on ``queue`` again, or fail the test.

    The window a received message is held out of sight for is SQS's timer, so a
    test that asserts on it has to wait it out — but for the *state* and not for
    a duration: this returns the moment the message is back, so a loaded runner
    only makes it slower, never wrong. It reads the queue's counts rather than
    receiving, because a receive is what would take the message and spend one of
    its delivery attempts, which is the one thing a test measuring the window
    must not do.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if (await queue_depth(sqs, queue))[0] >= 1:
            return
        await asyncio.sleep(0.25)
    pytest.fail(f"nothing was visible on the queue within {timeout:.0f}s")


async def _poll_until_delivered(
    consumer: JobConsumer, deliveries: int, *, timeout: float = _POLL_TIMEOUT
) -> None:
    """Poll until the consumer has received ``deliveries`` messages in total.

    The visibility timeout ends when it ends — measured at a little over the
    configured second, because SQS expires it in its own sweeps — so a
    redelivery is waited *for* rather than slept at. Polling an empty queue costs
    nothing and touches nothing, and each poll is a receive attempt, so the loop
    stops as soon as the count is reached rather than polling to a deadline.
    """
    deadline = time.monotonic() + timeout
    while consumer.counters.received < deliveries and time.monotonic() < deadline:
        await consumer.poll_once()
        if consumer.counters.received < deliveries:
            await asyncio.sleep(0.25)


async def _poll_until_published(
    sqs: Any, queues: Queues, consumer: JobConsumer, *, timeout: float = _POLL_TIMEOUT
) -> dict[str, Any] | None:
    """Poll until a result reaches the results queue, or give up.

    A redelivery can land on a claim that is still fresh — SQS expires a
    visibility timeout on its own schedule, and the boundary between "the worker
    is gone" and "the worker is still running" is a second wide — and that
    delivery is left on the queue and comes back on the next timer. So the retry
    tests wait for the *outcome* rather than for one particular delivery.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        await consumer.poll_once()
        messages = await drain_queue(sqs, queues.results)
        if messages:
            return messages[0]
        await asyncio.sleep(0.25)
    return None


async def _await_dead_letter(
    sqs: Any, queues: Queues, *, timeout: float = _POLL_TIMEOUT
) -> dict[str, Any] | None:
    """The message redrive carries to the DLQ, waited for while driving the source queue.

    SQS decides whether a message has been received too often when it *receives*
    it, so waiting on the DLQ alone waits forever. Each pass here checks the DLQ
    and then makes another receive attempt on the source queue with no
    visibility, so the count keeps climbing and the redrive policy can act.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        arrived = await drain_queue(sqs, queues.dead_letters)
        if arrived:
            return arrived[0]
        await sqs.receive_message(
            QueueUrl=queues.jobs, MaxNumberOfMessages=10, WaitTimeSeconds=0, VisibilityTimeout=0
        )
        await asyncio.sleep(0.2)
    return None


# ── The consumer ──────────────────────────────────────────────────────────────


@pytest.fixture
def storage() -> StubStorage:
    return StubStorage()


@pytest.fixture
def detector(monkeypatch: pytest.MonkeyPatch) -> StubDetector:
    stub = StubDetector()
    monkeypatch.setattr(indexer_sqs, "detect_faces", stub)
    return stub


@pytest.fixture
def matcher(monkeypatch: pytest.MonkeyPatch) -> StubMatcher:
    """Matching, replaced only where a test asks for it: otherwise it is real."""
    stub = StubMatcher()
    monkeypatch.setattr(indexer_sqs, "match_faces", stub)
    return stub


@pytest.fixture
def settings(queues: Queues) -> Config:
    """Configuration whose queues are this test's, and whose clocks are short."""
    return Config(
        sqs_job_queue_url=queues.jobs,
        sqs_results_queue_url=queues.results,
        sqs_max_messages=10,
        sqs_wait_time_seconds=0,
        sqs_visibility_timeout_seconds=_VISIBILITY_SECONDS,
        worker_concurrency=2,
        match_max_distance=0.6,
        match_neighbours=5,
        s3_allowed_buckets=[_BUCKET],
        jwks_url="http://test/jwks",
    )


@pytest.fixture
def session_factory(engine: AsyncEngine) -> Any:
    return create_session_factory(engine)


def _with_window(
    sqs: Any,
    settings: Config,
    storage: StubStorage,
    session_factory: Any,
    *,
    seconds: int,
) -> JobConsumer:
    """The ``consumer`` fixture's consumer, configured with this window.

    A test uses this when the module's one second is too short for what it has
    to observe — a held message read back, or a redelivery meeting work already
    done — and the value it passes is ``_LONG_VISIBILITY_SECONDS``, which says
    why. Everything else about the consumer is the fixture's: the same storage
    double, the same ledger sessions, the same real matcher under the same
    doubles.
    """
    return JobConsumer(
        client=sqs,
        settings=settings.model_copy(update={"sqs_visibility_timeout_seconds": seconds}),
        storage=storage,
        engine=object(),
        session_factory=session_factory,
    )


@pytest.fixture
def consumer(
    sqs: Any,
    settings: Config,
    storage: StubStorage,
    detector: StubDetector,
    session_factory: Any,
) -> JobConsumer:
    """The real consumer, the real ledger and the real matcher; dlib and B2 doubled.

    The window is the module's own second, which is what makes a redelivery
    provokable in about that long. A test that has to *read* the held state
    needs the longer one: :func:`_with_window` builds the same consumer with it.
    """
    return _with_window(
        sqs, settings, storage, session_factory, seconds=settings.sqs_visibility_timeout_seconds
    )


def _result_for(body: str, matches: list[Match]) -> str:
    """The result body a completed job with these matches would publish."""
    job = JobMessage.model_validate_json(body)
    return ResultMessage(
        message_type="result",
        schema_version=SCHEMA_VERSION,
        job_key=job.job_key,
        event_id=job.event_id,
        photo_id=job.photo_id,
        status="completed",
        faces_detected=1,
        matches=matches,
        error=None,
        processed_at=0,
    ).model_dump_json()


async def _row(session_factory: Any) -> ProcessedJob:
    """The ledger's row for the fixture job, read on a session of its own."""
    async with session_factory() as session:
        return (
            await session.execute(select(ProcessedJob).where(ProcessedJob.job_key == _JOB_KEY))
        ).scalar_one()


# ── The ledger's SQL ──────────────────────────────────────────────────────────


async def test_a_claim_is_taken_once_and_then_held(session: AsyncSession) -> None:
    """The first claim owns the job; the second finds the row and is refused.

    This is the rule that keeps two deliveries of one job from both running it,
    and it is the statement's own: the insert conflicts, the update's condition
    is false for a fresh ``processing`` row, and nothing is returned.
    """
    assert await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    assert not await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)

    row = (
        await session.execute(select(ProcessedJob).where(ProcessedJob.job_key == _JOB_KEY))
    ).scalar_one()
    assert row.status is JobStatus.PROCESSING
    assert row.event_id == _EVENT_ID
    assert row.photo_id == _PHOTO_ID
    assert row.completed_at is None
    assert row.result_id is None


async def test_a_claim_older_than_the_window_can_be_taken_again(session: AsyncSession) -> None:
    """A stale ``processing`` row is presumed abandoned, and the window is the caller's.

    An hour-old claim is taken with a one-minute window and refused with a
    two-hour one, on the same row — so the staleness is the argument's, and both
    sides of the comparison are the database's own clock. The re-claim also
    starts the window again, which the last assertion pins: without that, the row
    would stay stale and every following delivery could take it too.
    """
    await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    await session.execute(text("UPDATE processed_jobs SET received_at = now() - interval '1 hour'"))
    await session.commit()

    assert not await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=7200)
    assert await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    assert not await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)


@pytest.mark.parametrize(
    ("finish", "status"),
    [
        pytest.param(mark_job_completed, JobStatus.COMPLETED, id="completed"),
        pytest.param(mark_job_failed, JobStatus.FAILED, id="failed"),
    ],
)
async def test_a_terminal_row_is_never_claimed_again(
    session: AsyncSession, finish: Any, status: JobStatus
) -> None:
    """Done is done, however old: no window makes a result get published twice.

    Both terminal states behave the same way, because both mean a result has
    already been published — which is what a redelivery has to be acknowledged
    against, not re-run.
    """
    await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    await finish(session, _JOB_KEY, result_id="msg-1")
    await session.execute(text("UPDATE processed_jobs SET received_at = now() - interval '1 day'"))
    await session.commit()

    assert not await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=1)

    row = (
        await session.execute(select(ProcessedJob).where(ProcessedJob.job_key == _JOB_KEY))
    ).scalar_one()
    assert row.status is status
    assert row.result_id == "msg-1"
    assert row.completed_at is not None


async def test_a_claim_taken_over_cannot_have_its_result_overwritten(
    session: AsyncSession,
) -> None:
    """Two workers of one job must not leave the ledger holding two verdicts.

    A pipeline that outlives the visibility window is claimed a second time —
    that is what the window is for — so the displaced worker and the one that
    took the claim over both reach their terminal write, and both have already
    published a result by then. One says ``completed``, the other ``failed``,
    and an unconditional update would keep whichever landed last: the ledger
    would hold a state that contradicts one of the two results Events was sent,
    and every later delivery would be judged against it. Fenced on the row
    still being ``processing``, the first terminal write wins and the second
    is refused.
    """
    await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    # The window the first claim was given expires while its pipeline is still
    # running, and the next delivery takes the claim over.
    await session.execute(text("UPDATE processed_jobs SET received_at = now() - interval '1 hour'"))
    await session.commit()
    assert await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)

    # Worker B takes the claim over, finishes, and writes its verdict...
    await mark_job_failed(session, _JOB_KEY, result_id="msg-b")
    # ...and only then does worker A, which it displaced, write its own.
    await mark_job_completed(session, _JOB_KEY, result_id="msg-a")

    row = (
        await session.execute(select(ProcessedJob).where(ProcessedJob.job_key == _JOB_KEY))
    ).scalar_one()
    assert row.status is JobStatus.FAILED
    assert row.result_id == "msg-b"


# ── Two writers at once ───────────────────────────────────────────────────────


class _UncommittedSession(AsyncSession):
    """A session whose commit parks until the test releases it.

    ``claim_job`` and the terminal marks are one statement and one commit each,
    and two calls started from one barrier are not reliably concurrent: the
    first can commit whole before the second has issued its statement, and then
    the second merely reads a row that is already there — the easy case, which
    every version of these rules gets right, including a read followed by a
    write. What makes the two tests below about the database is a row that
    exists and is visible to nobody: the first writer's statement has landed,
    its transaction is open, and the second writer's statement is issued against
    it. Parking the commit is what holds that state: ``reached`` is set once the
    commit has been asked for — the statement is in — and the commit itself
    happens when the caller sets ``release``. The events belong to the caller so
    the handoff is something the test waits for rather than sleeps at.

    It is an ``AsyncSession`` rather than a wrapper around one: the calls under
    test are handed the type their signatures declare, and the only thing that
    differs from a session built by ``create_session_factory`` is when the
    commit at the end of the statement happens.
    """

    def __init__(
        self, engine: AsyncEngine, *, reached: asyncio.Event, release: asyncio.Event
    ) -> None:
        super().__init__(bind=engine, expire_on_commit=False)
        self.reached = reached
        self.release = release

    async def commit(self) -> None:
        self.reached.set()
        await self.release.wait()
        await super().commit()


async def _await_waiting_on_a_lock(
    session: AsyncSession, pid: int, *, timeout: float = _POLL_TIMEOUT
) -> None:
    """Wait until PostgreSQL reports the backend ``pid`` blocked on a lock.

    Whether the two writers really were in flight together is a fact about their
    two backends, so it is read from the process that serialized them rather
    than inferred from the shape of the calls: a statement competing for a row
    an uncommitted transaction holds is stated as ``wait_event_type = 'Lock'``.
    The loop returns the moment that state exists, so a loaded machine makes it
    slower and never wrong; a writer that never waited fails the test.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        # A transaction's statistics snapshot is the one it has already read,
        # and ``pg_stat_clear_snapshot`` is the way out of it: without this the
        # poll could keep answering from the state before the other writer
        # blocked. Measured against this deployment's PostgreSQL 18, the
        # backend's state is re-read on every statement anyway; one round trip
        # buys not having to depend on that.
        await session.execute(text("SELECT pg_stat_clear_snapshot()"))
        waiting = await session.scalar(
            text("SELECT wait_event_type FROM pg_stat_activity WHERE pid = :pid"),
            {"pid": pid},
        )
        if waiting == "Lock":
            return
        await asyncio.sleep(0.05)
    pytest.fail(f"backend {pid} was never blocked on a lock within {timeout:.0f}s")


async def test_two_concurrent_claims_of_one_job_key_yield_exactly_one_claimant(
    session: AsyncSession,
) -> None:
    """Two deliveries claiming one job in the same instant: one owns it, one is refused.

    This is the collision ``claim_job``'s single statement exists for. The first
    claim's row is written and uncommitted when the second's statement arrives,
    so the second collides with it, waits for that transaction to end, and then
    re-evaluates its own condition against a row that is now fresh and
    ``processing`` — and takes the refusal rather than the claim. A claim that
    read the ledger and then wrote it would have both callers read "no row" and
    both answer yes: two workers running one photo, two results published for
    one job.

    The loser's evidence is asserted on both surfaces. ``claim_job`` answers
    ``False``, and ``existing_job`` — the read the consumer makes of a delivery
    it did not claim — finds ``processing`` and no terminal state: "someone else
    is on it", which is what tells the delivery to leave the message for
    redelivery, where a terminal row would have told it the work was done and
    the message safe to acknowledge. Nothing the loser did reaches the ledger
    either — one row, still in flight, with no result id and no completion — so
    the second delivery cannot finish a job it never held.

    Both claims are genuinely in flight: the first's statement has landed, the
    second's is blocked on its uncommitted row — read off ``pg_stat_activity``
    rather than slept at — and only then is the first commit released.
    """
    job_key = f"evt:{uuid4()}/photo:{uuid4()}"
    first_engine = create_engine(str(config.postgres_dsn))
    second_engine = create_engine(str(config.postgres_dsn))
    first_reached = asyncio.Event()
    release_first = asyncio.Event()
    first_held = _UncommittedSession(first_engine, reached=first_reached, release=release_first)

    try:
        async with first_held as first, create_session_factory(second_engine)() as second:
            second_pid = await second.scalar(text("SELECT pg_backend_pid()"))
            claim_first = asyncio.create_task(
                claim_job(
                    first,
                    job_key,
                    _EVENT_ID,
                    _PHOTO_ID,
                    stale_after_seconds=60,
                )
            )
            await asyncio.wait_for(first_reached.wait(), timeout=_POLL_TIMEOUT)
            claim_second = asyncio.create_task(
                claim_job(second, job_key, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
            )
            await _await_waiting_on_a_lock(session, second_pid)
            release_first.set()
            claimed = await asyncio.gather(claim_first, claim_second)
            observed = await existing_job(second, job_key)

        assert claimed == [True, False], "exactly one of the two deliveries owns the job"
        assert observed is not None
        assert observed.status is JobStatus.PROCESSING
        assert observed.completed_at is None
        assert observed.result_id is None
    finally:
        await first_engine.dispose()
        await second_engine.dispose()

    assert await session.scalar(select(func.count()).select_from(ProcessedJob)) == 1


async def test_a_takeover_racing_a_terminal_write_leaves_the_terminal_state_standing(
    session: AsyncSession,
) -> None:
    """A claim arriving while the displaced worker's result is being written must lose.

    The row the takeover is issued against is the one its window left behind:
    ``processing``, and older than the window — so a claim that decided from a
    read of the ledger would take it over and hand the job to a second worker
    while the first was still finishing it. ``claim_job``'s condition rides in
    its statement, and the statement waits on the terminal write's row lock
    before re-evaluating it: the row it finds is ``completed``, and the claim is
    refused. That is the order worth pinning, because the fence lets the other
    one through: a takeover that landed first restores ``processing``, which
    ``_finish_job``'s own fence still writes its verdict over — a stale claim is
    not a veto on a result, and the result is the ledger's last word either way.

    The assertions are about the state that promise is about: terminal, holding
    that result id, and not returned to ``processing``. A claim that took the
    row over would fail every one of them, and would fail them while leaving the
    row count at one — the count alone would have missed it. The displaced
    worker's statement has landed and its transaction is open while the
    takeover's statement is blocked on that row, which ``pg_stat_activity``
    reports and the test waits for rather than sleeps at.
    """
    job_key = f"evt:{uuid4()}/photo:{uuid4()}"
    await claim_job(session, job_key, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    # The claim outlives the window the deployment gives it, so the next
    # delivery may take it over.
    await session.execute(text("UPDATE processed_jobs SET received_at = now() - interval '1 hour'"))
    await session.commit()

    stale = await session.scalar(
        text(
            "SELECT received_at <= now() - interval '60 seconds' FROM processed_jobs "
            "WHERE job_key = :key"
        ),
        {"key": job_key},
    )
    assert stale is True, "the premise: this claim is inside the window that may be taken over"

    first_engine = create_engine(str(config.postgres_dsn))
    second_engine = create_engine(str(config.postgres_dsn))
    write_reached = asyncio.Event()
    release_write = asyncio.Event()
    displaced_held = _UncommittedSession(first_engine, reached=write_reached, release=release_write)

    try:
        async with displaced_held as displaced, create_session_factory(second_engine)() as taker:
            taker_pid = await taker.scalar(text("SELECT pg_backend_pid()"))
            write = asyncio.create_task(mark_job_completed(displaced, job_key, result_id="msg-a"))
            await asyncio.wait_for(write_reached.wait(), timeout=_POLL_TIMEOUT)
            takeover = asyncio.create_task(
                claim_job(taker, job_key, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
            )
            await _await_waiting_on_a_lock(session, taker_pid)
            release_write.set()
            _, claimed = await asyncio.gather(write, takeover)
            after = await existing_job(taker, job_key)

        assert claimed is False, "a terminal row is not claimable, however stale its claim was"
        assert after is not None
        assert after.status is JobStatus.COMPLETED
        assert after.result_id == "msg-a"
        assert after.completed_at is not None
    finally:
        await first_engine.dispose()
        await second_engine.dispose()

    assert await session.scalar(select(func.count()).select_from(ProcessedJob)) == 1


async def test_existing_job_reports_each_state_and_nothing_for_an_unknown_key(
    session: AsyncSession,
) -> None:
    """The read carries the identities too, which is what a reused key is caught by."""
    assert await existing_job(session, _JOB_KEY) is None

    await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    claimed = await existing_job(session, _JOB_KEY)
    assert claimed is not None
    assert claimed.status is JobStatus.PROCESSING
    assert (claimed.event_id, claimed.photo_id) == (_EVENT_ID, _PHOTO_ID)

    await mark_job_failed(session, _JOB_KEY, result_id="msg-1")
    failed = await existing_job(session, _JOB_KEY)
    assert failed is not None
    assert failed.status is JobStatus.FAILED


async def test_the_ledger_is_durable_across_sessions(
    engine: AsyncEngine, session: AsyncSession
) -> None:
    """A claim committed by one session is visible to another — that is the point."""
    assert await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)

    async with create_session_factory(engine)() as other:
        visible = await existing_job(other, _JOB_KEY)
        assert visible is not None, "the claim the first session committed is not visible here"
        assert visible.status is JobStatus.PROCESSING
        assert not await claim_job(other, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)


async def test_a_result_id_is_recorded_with_the_terminal_state(session: AsyncSession) -> None:
    """The id of the published result is the receipt a redelivery is checked against."""
    await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)

    await mark_job_completed(session, _JOB_KEY, result_id="msg-abc")

    row = (
        await session.execute(select(ProcessedJob).where(ProcessedJob.job_key == _JOB_KEY))
    ).scalar_one()
    assert row.result_id == "msg-abc"
    assert row.completed_at is not None
    assert await session.scalar(select(func.count()).select_from(ProcessedJob)) == 1


async def test_a_terminal_row_with_no_result_id_is_fenced_all_the_same(
    session: AsyncSession,
) -> None:
    """What the fence is written on is the status, and this is the case that proves it.

    ``result_id`` is NULL in two different situations — nothing has been
    published yet, and the queue accepted the result but answered without a
    ``MessageId`` — so NULL does not mean "not finished". ``database/models.py``
    says exactly that of the column, and this is the row it describes.

    A fence written as ``result_id IS NULL`` rather than
    ``status = 'processing'`` passes every other test in this module, because
    every other one finishes with an id. It fails here: the row is ``completed``
    and a displaced worker's ``failed`` would overwrite it. That is the
    contradiction the fence exists to prevent — the ledger holding a verdict
    Events was never sent — and the redelivery that followed would be judged
    against it. Every other test in this module would still pass, which is why
    this one is here: the mechanism is what is pinned, not its effect on the
    cases that happen to carry an id.
    """
    await claim_job(session, _JOB_KEY, _EVENT_ID, _PHOTO_ID, stale_after_seconds=60)
    # The publish succeeded and the queue answered no MessageId.
    await mark_job_completed(session, _JOB_KEY, result_id=None)

    # A worker this one displaced, whose pipeline outlived the visibility
    # window, reaches its own terminal write — with the opposite verdict.
    await mark_job_failed(session, _JOB_KEY, result_id="msg-b")

    row = (
        await session.execute(select(ProcessedJob).where(ProcessedJob.job_key == _JOB_KEY))
    ).scalar_one()
    assert row.status is JobStatus.COMPLETED
    assert row.result_id is None
    assert row.completed_at is not None


# ── The consumer over a real queue ────────────────────────────────────────────


async def test_a_job_is_run_its_result_published_and_its_message_deleted(
    sqs: Any, queues: Queues, consumer: JobConsumer, detector: StubDetector, session_factory: Any
) -> None:
    """The whole hop: a message arrives, a result leaves, the message goes.

    The row keeps the id of the message that actually landed on the results
    queue, read back off the queue rather than from the send's return value —
    which is the only way to check that the id recorded is the id Events sees.
    """
    detector.faces = 2
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1

    published = await _await_message(sqs, queues.results)
    assert published is not None, f"no result reached the results queue: {consumer.counters}"
    result = parse_results_queue_message(published["Body"])
    assert result.job_key == _JOB_KEY
    assert result.event_id == _EVENT_ID
    assert result.photo_id == _PHOTO_ID
    assert result.status == "completed"
    assert result.faces_detected == 2
    assert result.matches == []
    assert result.error is None

    assert await queue_depth(sqs, queues.jobs) == (0, 0)
    assert await consumer.poll_once() == 0

    row = await _row(session_factory)
    assert row.status is JobStatus.COMPLETED
    assert row.result_id == published["MessageId"]


async def test_a_permanent_failure_publishes_a_terminal_result_and_deletes_the_message(
    sqs: Any, queues: Queues, consumer: JobConsumer, storage: StubStorage, session_factory: Any
) -> None:
    """A refusal about the photo reaches Events with its code, and the message goes."""
    storage.failure = ObjectNotFound("gone")
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1

    published = await _await_message(sqs, queues.results)
    assert published is not None
    result = parse_results_queue_message(published["Body"])
    assert result.status == "failed"
    assert result.error == "object_not_found"

    assert await queue_depth(sqs, queues.jobs) == (0, 0)
    row = await _row(session_factory)
    assert row.status is JobStatus.FAILED
    assert row.result_id == published["MessageId"]


async def test_a_transient_failure_leaves_the_message_invisible_and_undeleted(
    sqs: Any, queues: Queues, settings: Config, storage: StubStorage, session_factory: Any
) -> None:
    """Nothing is published and nothing is acknowledged: SQS holds the message.

    The queue's own count says so: the message is not visible (the receive
    claimed it for the configured visibility timeout) and it has not been
    deleted, which is the state redrive exists to act on.

    The window this test runs with is the longer one, and that is the whole
    reason it does not use the ``consumer`` fixture: "invisible" is true only
    while the window runs — the same reading a second later says the opposite —
    so at the module's one-second window this assertion is a race against SQS's
    timer, and a loaded runner loses it and reports a product defect. See
    ``_LONG_VISIBILITY_SECONDS``.
    """
    consumer = _with_window(
        sqs,
        settings,
        storage,
        session_factory,
        seconds=_LONG_VISIBILITY_SECONDS,
    )
    storage.failure = TransientStorageError("b2 said 503")
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1

    assert await queue_depth(sqs, queues.jobs) == (0, 1)
    assert await drain_queue(sqs, queues.results) == []
    row = await _row(session_factory)
    assert row.status is JobStatus.PROCESSING
    assert consumer.counters.retried == 1


async def test_a_redelivered_job_is_retried_and_can_succeed(
    sqs: Any, queues: Queues, consumer: JobConsumer, storage: StubStorage
) -> None:
    """The second delivery runs the job again once its claim has gone stale.

    The visibility timeout has expired by then, which is also the window after
    which the first claim is presumed abandoned — so the retry is a retry, not a
    duplicate the row blocks.
    """
    storage.failure = TransientStorageError("b2 said 503")
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())
    assert await consumer.poll_once() == 1

    storage.failure = None
    published = await _poll_until_published(sqs, queues, consumer)

    assert published is not None, "the retry never published a result"
    assert parse_results_queue_message(published["Body"]).status == "completed"
    assert await queue_depth(sqs, queues.jobs) == (0, 0)
    assert consumer.counters.published == 1
    assert consumer.counters.retried == 1
    assert consumer.counters.received >= 2, "the job was never redelivered"


async def test_a_database_failure_on_the_last_delivery_still_settles_the_ledger(
    sqs: Any,
    queues: Queues,
    consumer: JobConsumer,
    session_factory: Any,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A failure that aborted the transaction does not cost the ledger its last write.

    PostgreSQL refuses every statement after one fails until the transaction is
    rolled back, and the terminal mark is a statement: without the rollback the
    row would keep its ``processing`` claim while Events had already been told
    the job failed, and the DLQ event would go uncounted. The failure here is a
    real statement against a table that does not exist, so the transaction really
    is aborted rather than merely reported as failed.
    """

    async def aborted(session: Any, faces: Any, *, settings: Any) -> list[Any]:
        await session.execute(text("SELECT * FROM a_table_that_does_not_exist"))
        return []

    monkeypatch.setattr(indexer_sqs, "match_faces", aborted)
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1
    assert consumer.counters.retried == 1, "a database failure is transient"

    await _poll_until_delivered(consumer, _MAX_RECEIVE_COUNT)

    published = await _await_message(sqs, queues.results)
    assert published is not None, "the last delivery published no terminal result"
    result = parse_results_queue_message(published["Body"])
    assert result.status == "failed"
    assert result.error == "database_error"
    assert consumer.counters.dlq_events == 1

    row = await _row(session_factory)
    assert row.status is JobStatus.FAILED
    assert row.result_id == published["MessageId"]


async def test_a_second_delivery_of_a_finished_job_is_acknowledged_without_a_second_result(
    sqs: Any, queues: Queues, consumer: JobConsumer
) -> None:
    """The same job_key twice: one result, both messages gone.

    This is the producer sending the same job twice, and it exercises the same
    acknowledgement a redelivery after a failed delete takes: the row already
    says completed, so the delivery is acknowledged and nothing is run.
    """
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())
    assert await consumer.poll_once() == 1
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1

    assert await queue_depth(sqs, queues.jobs) == (0, 0)
    assert consumer.counters.duplicates == 1
    assert consumer.counters.published == 1
    assert len(await drain_queue(sqs, queues.results)) == 1


async def test_a_database_outage_costs_the_message_the_dlq_and_an_alarm_line(
    sqs: Any, queues: Queues, settings: Config, storage: StubStorage, detector: StubDetector
) -> None:
    """A worker whose database is gone publishes nothing, and the DLQ event is the trace.

    This is the case that counter exists for. ``claim_job`` raises on every
    delivery, so no result is ever published and no ledger row is written; the
    message climbs the redrive policy's deliveries and is collected, with the
    log line and the count as the only sign that a photo went unannounced. The
    database here is a port nothing listens on, so the failure is a real
    connection error rather than a double.
    """
    unreachable = create_engine("postgresql+psycopg://smartdrive:smartdrive@localhost:1/smartdrive")
    consumer = JobConsumer(
        client=sqs,
        settings=settings,
        storage=storage,
        engine=object(),
        session_factory=create_session_factory(unreachable),
    )
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    await _poll_until_delivered(consumer, _MAX_RECEIVE_COUNT)

    assert consumer.counters.published == 0
    assert consumer.counters.retried == _MAX_RECEIVE_COUNT
    assert consumer.counters.dlq_events == 1

    arrived = await _await_dead_letter(sqs, queues)
    assert arrived is not None, "the message never reached the dead-letter queue"
    assert await drain_queue(sqs, queues.results) == []
    await unreachable.dispose()


async def test_a_job_key_reused_for_another_photo_is_left_on_the_queue(
    sqs: Any, queues: Queues, consumer: JobConsumer
) -> None:
    """Two photos under one key: the second is neither run nor deleted.

    The ledger is keyed by the producer's ``job_key`` alone, so the second photo
    arrives at a claim that is already taken and then, once the first is
    terminal, at a row that says "done". Acknowledging it there would delete a
    message whose photo no result was ever published about — the silent loss the
    whole ledger exists to prevent — so the row's own identities are compared and
    a key reused for a different photo is left for redrive, where the DLQ and its
    alarm can see it.
    """
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())
    assert await consumer.poll_once() == 1

    other = _job_body(photo_id="11111111-2222-4333-8444-555555555555")
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=other)
    await _poll_until_delivered(consumer, 2)

    assert consumer.counters.reused_keys == 1
    assert consumer.counters.duplicates == 0
    assert consumer.counters.published == 1
    assert len(await drain_queue(sqs, queues.results)) == 1
    # The second message is not deleted: it is still on the queue, waiting to be
    # delivered again (or collected, if this was its last attempt). Which of the
    # two waiting states the reading lands on is how far into the visibility
    # window it happens to fall — this window is the module's one second, so the
    # delivery's own timer decides — and what matters is that the message was
    # not acknowledged at all.
    held = await queue_depth(sqs, queues.jobs)
    assert sum(held) == 1, f"the second message was acknowledged: {held}"


async def test_two_deliveries_of_one_job_in_a_batch_produce_one_result(
    sqs: Any,
    queues: Queues,
    settings: Config,
    storage: StubStorage,
    detector: StubDetector,
    session_factory: Any,
) -> None:
    """Two messages for one job_key arriving together: one runs, one waits.

    The second delivery finds the claim already taken and is left on the queue
    rather than acknowledged — deleting it would drop the job if the first
    worker died. It comes back after the visibility timeout, finds the row
    terminal, and is acknowledged then.

    The window is the longer one (``_LONG_VISIBILITY_SECONDS``), and that is
    what keeps this test about the rule rather than about the clock: the
    redelivery is only the duplicate this test is about if the row it meets is
    terminal, and it meets one only if the batch finished inside the window —
    a fact about the machine rather than about the consumer. A one-second window
    makes that a bet, and this test lost it once in a full-suite run under
    concurrent load, the second delivery meeting work still in flight; the bet
    is not one the rule requires, because nothing here waits for the window's
    length, only for its expiry.

    ``detector`` is asked for by name, as it is by the ``consumer`` fixture this
    test builds its consumer in place of: without it the real dlib runs over
    this module's stub image bytes, the job is refused as ``invalid_image``, and
    the two deliveries are of a *failed* job — every assertion below still
    passes, which is why the result's status is read back as well.
    """
    consumer = _with_window(
        sqs,
        settings,
        storage,
        session_factory,
        seconds=_LONG_VISIBILITY_SECONDS,
    )
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 2

    assert consumer.counters.published == 1
    drained = await drain_queue(sqs, queues.results)
    assert len(drained) == 1
    # The job that ran succeeded, so what the duplicate was judged against is a
    # completed row rather than a failure this test would otherwise read past.
    assert parse_results_queue_message(drained[0]["Body"]).status == "completed"

    await _poll_until_delivered(consumer, 3)

    assert await queue_depth(sqs, queues.jobs) == (0, 0)
    assert consumer.counters.published == 1
    assert consumer.counters.duplicates == 1


# ── Redrive and the dead-letter queue ─────────────────────────────────────────


async def test_an_unparseable_message_is_left_for_redrive_reaches_the_dlq(
    sqs: Any, queues: Queues, consumer: JobConsumer
) -> None:
    """Nothing is published for a body that is not a job, and redrive collects it.

    The message is delivered ``maxReceiveCount`` times — the last delivery is
    the one whose count reaches the maximum — and is then moved to the DLQ
    rather than redelivered. Nothing reaches the results queue at any point,
    which is the cost this rule carries: Events is never told about this photo.
    """
    sent = await sqs.send_message(QueueUrl=queues.jobs, MessageBody="not json at all")

    assert await consumer.poll_once() == 1
    assert consumer.counters.refused == 1
    # Undeleted. The window here is the module's one second — the redelivery
    # waited for below needs it short — so which of the two waiting states this
    # reading lands on is the delivery's timer, not something about the
    # consumer; the redelivery that follows is what proves it is still SQS's.
    held = await queue_depth(sqs, queues.jobs)
    assert sum(held) == 1, f"the message was acknowledged: {held}"

    await _poll_until_delivered(consumer, _MAX_RECEIVE_COUNT)
    assert consumer.counters.dlq_events == 1, "the last delivery was not counted as a DLQ event"

    arrived = await _await_dead_letter(sqs, queues)
    assert arrived is not None, "the message never reached the dead-letter queue"
    assert arrived["Body"] == "not json at all"
    assert arrived["MessageId"] == sent["MessageId"], "redrive carried a different message"
    # The redrive rule, measured on the queues rather than on a counter: the
    # source queue gave the message up to the DLQ and holds nothing, and the one
    # the DLQ has is the message this test sent. How many deliveries it took is
    # SQS's business — the DLQ copy's own receive count starts fresh, so it
    # cannot testify to it — and the delivery *at* the maximum is what the
    # escalation test measures, by publishing where a lower one would not.
    assert await queue_depth(sqs, queues.jobs) == (0, 0)
    assert await drain_queue(sqs, queues.results) == []


async def test_the_last_delivery_publishes_a_terminal_result_but_does_not_delete(
    sqs: Any, queues: Queues, consumer: JobConsumer, storage: StubStorage, session_factory: Any
) -> None:
    """A transient failure on the delivery redrive will not repeat becomes terminal.

    Events is told the job failed — with the code of the failure that kept it
    from succeeding — while the message is left for redrive, so the payload that
    caused it reaches the DLQ and an operator keeps the evidence. Both halves are
    asserted: the result on one queue, the message on its way to the other.
    """
    storage.failure = TransientStorageError("b2 said 503")
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1
    assert await drain_queue(sqs, queues.results) == []

    # The first delivery was short of the maximum and was retried; the second is
    # the one redrive will not repeat, and it is the one that publishes.
    assert consumer.counters.retried == 1
    await _poll_until_delivered(consumer, _MAX_RECEIVE_COUNT)

    published = await _await_message(sqs, queues.results)
    assert published is not None, "the last delivery published no terminal result"
    result = parse_results_queue_message(published["Body"])
    assert result.status == "failed"
    assert result.error == "transient_storage_error"
    assert consumer.counters.dlq_events == 1

    row = await _row(session_factory)
    assert row.status is JobStatus.FAILED
    assert row.result_id == published["MessageId"]

    arrived = await _await_dead_letter(sqs, queues)
    assert arrived is not None, "the message never reached the dead-letter queue"
    assert await queue_depth(sqs, queues.jobs) == (0, 0)


async def test_a_job_whose_result_is_too_large_goes_to_the_dlq_unpublished(
    sqs: Any, queues: Queues, consumer: JobConsumer, matcher: StubMatcher
) -> None:
    """The one failure that can neither be sent nor announced.

    A result is as large as its matches and its echoed correlation strings, and
    SQS's body cap is 256 KiB: this job matches enough users for the body to
    exceed it. The send is refused before it leaves — a retry cannot shrink the
    body, so it is permanent — and the terminal result that would report it
    carries the same matches, so nothing can be announced either. The message is
    left for redrive, which is the only place this job's outcome can be seen.

    The matches are the lever, not the ``job_key``: a key long enough to push the
    result past the cap pushes the job message past it first, because both carry
    the same key and the job body is the *larger* of the two for this fixture's
    shape (by 77 bytes, measured — it carries the object location, which the
    result does not), so the message could never be sent at all. LocalStack
    enforces the cap on the raw body, so the premise can be asserted here rather
    than taken on trust.
    """
    matcher.matches = [Match(user_id=uuid4(), distance=0.1) for _ in range(_MATCHES_PAST_THE_CAP)]
    body = _job_body()
    result = _result_for(body, matcher.matches)
    assert len(body.encode()) <= MAX_MESSAGE_BYTES, "the job message itself must be sendable"
    assert len(result.encode()) > MAX_MESSAGE_BYTES, "the premise: this result cannot be sent"

    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=body)

    assert await consumer.poll_once() == 1
    assert consumer.counters.refused == 1, "an over-long result is permanent, not a retry"
    assert consumer.counters.retried == 0
    # Left on the queue, whichever side of the visibility window the reading
    # lands on: the message must not be acknowledged. The window is the module's
    # one second here because the redelivery this test goes on to wait for needs
    # it short.
    held = await queue_depth(sqs, queues.jobs)
    assert sum(held) == 1, f"the message was acknowledged: {held}"

    await _poll_until_delivered(consumer, 2)

    arrived = await _await_dead_letter(sqs, queues)
    assert arrived is not None, "the message never reached the dead-letter queue"
    assert await drain_queue(sqs, queues.results) == []


async def test_a_visible_message_is_received_for_the_configured_visibility_timeout(
    sqs: Any, queues: Queues, settings: Config, storage: StubStorage, session_factory: Any
) -> None:
    """The timeout on the receive is the configured one, measured on the queue.

    The consumer overrides the queue's own default, so the deployment's setting
    decides how long a claimed message stays out of every other consumer's
    reach — and, with it, how long a crashed worker's job waits before its
    redelivery can be claimed. Both halves are measured rather than assumed: the
    queue's own default is five minutes (``_QUEUE_DEFAULT_VISIBILITY_SECONDS``),
    so a consumer that stopped naming its own timeout is caught here instead of
    silently falling back to a value that happens to be right, and the window
    this test configures is long enough that reading the held state is not a
    race against it (:data:`_LONG_VISIBILITY_SECONDS`). The return is waited
    for rather than slept at, so a loaded runner only makes this slower.
    """
    consumer = _with_window(
        sqs,
        settings,
        storage,
        session_factory,
        seconds=_LONG_VISIBILITY_SECONDS,
    )
    storage.failure = TransientStorageError("b2 said 503")
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_job_body())

    assert await consumer.poll_once() == 1

    # Invisible now, and for the configured window rather than the queue's own:
    # the receive named the timeout it was made with.
    assert await queue_depth(sqs, queues.jobs) == (0, 1)

    # And visible again once that window has passed. Nothing receives it in the
    # meantime — the counts only read — so the delivery attempt the message
    # spends is the one the consumer made.
    await _await_visible(sqs, queues.jobs)
