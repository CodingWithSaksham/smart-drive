"""The payload contracts across the real wire, in both directions.

``schemas/fixtures/`` is what ``docs/contracts.md`` quotes, and
``tests/unit/test_contracts.py`` asserts every fixture against the models. What
no test could say from the fixtures alone is that the *documented* bodies are the
ones that actually cross the queue, so this module puts them there.

Each of the four message types is sent where it rides and read back through the
dispatcher that owns that queue — the two the retroactive matching feature adds
included, neither of which has a consumer yet — so the bytes are pinned across a
real SQS hop and not merely against a model. The forward pipeline goes further:
the documented job body is put on a real queue, the real consumer runs it, the
real publisher sends it back, and what arrives is compared with the documented
result bodies — one case per valid result fixture, so "completed with two
matches", "completed, nobody matched" and "completed, no faces at all" are each
pinned to the exact body the contract publishes for them. The comparison is
made on the two models rather than on the two files, because the models are what
both ends of the wire agree on.

The other direction is the one that must never happen. Every invalid job fixture
is put on the same queue, and none of them may produce a result, be acknowledged,
or reach object storage — the last one matters most for the fixtures whose
location is a signed URL: those are credentials in a legitimate field, and the
check that refuses them runs before anything is fetched. The rule itself
("never-parsed publishes nothing and is not deleted") is asserted of the fixtures,
not of one hand-written body, in ``tests/integration/test_sqs.py``; what is added
here is that the contract's own examples follow it, and that no fetch was even
attempted.

Nothing needs dlib, and no real user photo is involved: the engine is a double,
so the bytes the storage double returns are never decoded.
"""

from __future__ import annotations

import asyncio
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import uuid4

import aiobotocore.session
import numpy as np
import pytest
from conftest import build_schema_from_scratch, drain_queue, queue_depth
from sqlalchemy import select, text

from config import Config, config
from database.models import JobStatus, ProcessedJob
from database.session import create_engine, create_session_factory
from indexer import sqs as indexer_sqs
from indexer.inference import EMBEDDING_DIM, DetectedFace
from indexer.sqs import JobConsumer
from schemas.messages import (
    ContractError,
    Match,
    PresenceMessage,
    ResultMessage,
    ScanRequestMessage,
    parse_job_message,
    parse_job_queue_message,
    parse_result_message,
    parse_results_queue_message,
)

if TYPE_CHECKING:
    from collections.abc import AsyncIterator

    from pydantic import BaseModel
    from sqlalchemy.ext.asyncio import AsyncEngine

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]
_FIXTURES = SERVICE_ROOT / "schemas" / "fixtures"

# LocalStack's endpoint. The credentials are sentinels: LocalStack accepts
# anything, and reading the developer's real ones would make this suite depend on
# what their shell happens to hold.
_ENDPOINT = "http://localhost:4566"
_AWS_KWARGS = {
    "region_name": "us-east-1",
    "endpoint_url": _ENDPOINT,
    "aws_access_key_id": "test",
    "aws_secret_access_key": "test",
}

_BUCKET = "smartdrive-event-photos"

# One case per valid result fixture: the body the contract documents, and how
# many faces the pipeline detected for it. The matches are read from the same
# fixture, so the two sides of the comparison cannot drift apart in this file.
_ROUND_TRIPS = [
    pytest.param("result_valid.json", 2, id="faces-matched-a-user"),
    pytest.param("result_valid_nobody_matched.json", 2, id="faces-matched-nobody"),
    pytest.param("result_valid_no_matches.json", 0, id="no-face-in-the-photo"),
]

# The two types retroactive matching adds: the documented body, the queue it
# rides, the dispatcher that owns that queue and the model it must come back as.
# Nothing consumes either type yet — the API enqueues a scan request and the
# worker publishes a presence in later tasks — so what these cases pin is the half
# that exists now: the documented bytes survive a real queue, and the dispatcher
# of the queue they ride reads them back as the type they declare.
_QUEUE_ROUND_TRIPS = [
    pytest.param(
        "scan_request_valid.json",
        "jobs",
        parse_job_queue_message,
        ScanRequestMessage,
        id="scan-request-on-the-job-queue",
    ),
    pytest.param(
        "presence_valid.json",
        "results",
        parse_results_queue_message,
        PresenceMessage,
        id="presence-on-the-results-queue",
    ),
]

# Every job fixture except the one the contract accepts. Read from the directory
# rather than listed, so a fixture added by a later task is refused here without
# anyone remembering to add it.
_INVALID_JOBS = sorted(
    path.name for path in _FIXTURES.glob("job_*.json") if path.name != "job_valid.json"
)


def _read(name: str) -> str:
    """A fixture as the text a queue body would hold."""
    return (_FIXTURES / name).read_text(encoding="utf-8")


@dataclass(frozen=True)
class Queues:
    """The two queues one test runs against."""

    jobs: str
    results: str


@dataclass
class StubStorage:
    """Object storage, doubled — and asked for nothing it should not be."""

    image: bytes = b"the bytes of a photo, never decoded"
    references: list[str] = field(default_factory=list)

    async def download_image(self, storage_reference: str) -> bytes:
        self.references.append(storage_reference)
        return self.image


@dataclass
class StubDetector:
    """Detection, doubled: the faces a case declares, in the engine's own shape."""

    faces: int = 0

    def __call__(self, image_bytes: bytes, *, engine: Any, settings: Any) -> list[DetectedFace]:
        return [
            DetectedFace(
                embedding=np.zeros(EMBEDDING_DIM, dtype=np.float32),
            )
            for index in range(self.faces)
        ]


@dataclass
class StubMatcher:
    """Matching, doubled: the matches a case declares, as the contract's own type."""

    matches: list[Match] = field(default_factory=list)

    async def __call__(self, session: Any, faces: Any, *, settings: Any) -> list[Match]:
        return list(self.matches)


# ── The database ──────────────────────────────────────────────────────────────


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
async def empty_ledger(engine: AsyncEngine) -> None:
    """Every test starts with no rows, so nothing it asserts on is someone else's."""
    async with create_session_factory(engine)() as session:
        await session.execute(text("TRUNCATE processed_jobs, user_face_embeddings"))
        await session.commit()


@pytest.fixture
def session_factory(engine: AsyncEngine) -> Any:
    return create_session_factory(engine)


# ── The queues ────────────────────────────────────────────────────────────────


@pytest.fixture
async def sqs() -> AsyncIterator[Any]:
    """A client onto LocalStack, closed when the test ends."""
    aws_session = aiobotocore.session.get_session()
    async with aws_session.create_client("sqs", **_AWS_KWARGS) as client:
        yield client


@pytest.fixture
async def queues(sqs: Any) -> AsyncIterator[Queues]:
    """A jobs queue and a results queue, created for this test alone and deleted after.

    Unique names and a teardown delete: the LocalStack volume survives between
    runs, and a queue left behind would make this suite depend on what a previous
    one configured.
    """
    name = f"contracts-{uuid4().hex[:12]}"
    jobs = (await sqs.create_queue(QueueName=name))["QueueUrl"]
    results = (await sqs.create_queue(QueueName=f"{name}-results"))["QueueUrl"]

    yield Queues(jobs=jobs, results=results)

    for url in (jobs, results):
        await sqs.delete_queue(QueueUrl=url)


async def _await_messages(sqs: Any, queue: str, *, timeout: float = 8.0) -> list[dict[str, Any]]:
    """The first non-empty read of ``queue``, or nothing when the wait runs out."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        messages = await drain_queue(sqs, queue)
        if messages:
            return messages
        await asyncio.sleep(0.2)
    return []


async def _poll_until_delivered(
    consumer: JobConsumer, deliveries: int, *, timeout: float = 10.0
) -> None:
    """Poll until the consumer has received ``deliveries`` messages in total."""
    deadline = time.monotonic() + timeout
    while consumer.counters.received < deliveries and time.monotonic() < deadline:
        await consumer.poll_once()
        if consumer.counters.received < deliveries:
            await asyncio.sleep(0.25)


# ── The consumer, and its three doubles ───────────────────────────────────────


@pytest.fixture
def settings(queues: Queues) -> Config:
    """Configuration whose queues are this test's, and whose poll does not wait."""
    return Config(
        sqs_job_queue_url=queues.jobs,
        sqs_results_queue_url=queues.results,
        sqs_max_messages=10,
        sqs_wait_time_seconds=0,
        sqs_visibility_timeout_seconds=60,
        worker_concurrency=2,
        match_max_distance=0.6,
        match_neighbours=5,
        s3_allowed_buckets=[_BUCKET],
        jwks_url="http://test/jwks",
    )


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
    stub = StubMatcher()
    monkeypatch.setattr(indexer_sqs, "match_faces", stub)
    return stub


@pytest.fixture
def consumer(
    sqs: Any,
    settings: Config,
    storage: StubStorage,
    detector: StubDetector,
    matcher: StubMatcher,
    session_factory: Any,
) -> JobConsumer:
    """The real consumer, the real ledger and the real publisher; the stages doubled."""
    return JobConsumer(
        client=sqs,
        settings=settings,
        storage=storage,
        engine=object(),
        session_factory=session_factory,
    )


# ── Both directions of the contract, on the wire ──────────────────────────────


@pytest.mark.parametrize(("fixture_name", "queue", "parse", "model"), _QUEUE_ROUND_TRIPS)
async def test_the_documented_new_types_cross_the_queue_they_ride(
    fixture_name: str,
    queue: str,
    parse: Any,
    model: type[BaseModel],
    sqs: Any,
    queues: Queues,
) -> None:
    """A scan request and a presence, sent and read back as the type they declare.

    The body is the committed fixture *as text*, so what the queue carries is what
    the documentation carries; the fixture's own model is the expectation, so the
    comparison is field for field and a contract change that only updated one side
    fails here. The second half is the rule the two queues exist under: the same
    bytes are refused by the *other* queue's dispatcher, naming the type the body
    declared — a result off the job queue would otherwise be read as a job, and
    answering a message that was never a job is the failure this contract's
    discriminator exists to prevent.
    """
    documented = model.model_validate_json(_read(fixture_name))
    url = getattr(queues, queue)

    await sqs.send_message(QueueUrl=url, MessageBody=_read(fixture_name))

    messages = await _await_messages(sqs, url)
    assert len(messages) == 1, f"expected one message, saw {len(messages)}"
    published = parse(messages[0]["Body"])
    assert type(published) is model
    assert published == documented, "the queue changed a field of the documented body"

    other_queue = parse_results_queue_message if queue == "jobs" else parse_job_queue_message
    with pytest.raises(ContractError) as raised:
        other_queue(messages[0]["Body"])
    assert published.message_type in str(raised.value)


@pytest.mark.parametrize(("fixture_name", "faces"), _ROUND_TRIPS)
async def test_the_documented_job_round_trips_into_the_documented_result(
    fixture_name: str,
    faces: int,
    sqs: Any,
    queues: Queues,
    consumer: JobConsumer,
    detector: StubDetector,
    matcher: StubMatcher,
    session_factory: Any,
) -> None:
    """The fixtures are the wire: this body in, exactly that body out.

    The job body is the committed fixture *as text*, not a model this test built
    from it, so what the queue carries is what the documentation carries. The
    result is read back through the contract's parser and compared with the
    committed result fixture, field for field except ``processed_at`` — the one
    value the publisher decides — so a contract change that only updated the
    fixtures and not the pipeline, or the other way round, fails here.

    The queue is read once and counted: "one result" is only asserted by a read
    that could have returned two. The message is then gone from the jobs queue,
    which is the acknowledgement that may only follow a publish.
    """
    expected = ResultMessage.model_validate_json(_read(fixture_name))
    detector.faces = faces
    matcher.matches = list(expected.matches)

    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_read("job_valid.json"))

    assert await consumer.poll_once() == 1

    messages = await _await_messages(sqs, queues.results)
    assert len(messages) == 1, f"expected one result, saw {len(messages)}"
    published = parse_result_message(messages[0]["Body"])

    # ``processed_at`` is the one field the publisher fills in; everything else is
    # the documented body, compared through the contract's own model.
    assert published.model_dump(exclude={"processed_at"}) == expected.model_dump(
        exclude={"processed_at"}
    )
    assert published.processed_at > expected.processed_at

    _documented_job_is_answered_by(published, _read("job_valid.json"))
    assert await queue_depth(sqs, queues.jobs) == (0, 0), "the input was not acknowledged"

    async with session_factory() as session:
        row = await session.scalar(
            select(ProcessedJob).where(ProcessedJob.job_key == published.job_key)
        )
    assert row is not None, "the ledger has no row for a job whose result was published"
    assert row.status is JobStatus.COMPLETED
    assert row.result_id == messages[0]["MessageId"], (
        "the row does not carry the message Events got"
    )


def _documented_job_is_answered_by(published: ResultMessage, job_body: str) -> None:
    """The result answers the job the fixture names, field for field."""
    job = parse_job_message(job_body)
    assert (published.job_key, published.event_id, published.photo_id) == (
        job.job_key,
        job.event_id,
        job.photo_id,
    )
    assert published.schema_version == job.schema_version


async def test_every_invalid_job_fixture_is_refused_without_a_trace(
    sqs: Any,
    queues: Queues,
    consumer: JobConsumer,
    storage: StubStorage,
    session_factory: Any,
) -> None:
    """The contract's own bad examples, end to end: nothing published, nothing taken.

    All of them in one batch, because the point is the rule and not the bodies:
    none of these can be correlated with a result — that is what makes them
    unresolvable rather than merely broken — so none may be published for, and
    none may be acknowledged, because acknowledging one is losing it before
    redrive can carry it to the DLQ.

    The storage double is the other half. Several of these fixtures carry a
    signed URL in a legitimate field, and a signed URL is credentials: the check
    that refuses them runs on the message, so nothing was fetched, and the
    references list is empty at the end.
    """
    assert _INVALID_JOBS, "the contract's invalid fixtures were not found"
    for name in _INVALID_JOBS:
        await sqs.send_message(QueueUrl=queues.jobs, MessageBody=_read(name))

    # The batch is larger than the receive call's own limit, so this is more than
    # one poll — bounded here so a consumer that accepts one and drops the rest
    # fails on the count rather than hanging.
    await _poll_until_delivered(consumer, len(_INVALID_JOBS))

    assert consumer.counters.refused == len(_INVALID_JOBS)
    assert consumer.counters.published == 0
    assert consumer.counters.duplicates == 0
    assert await drain_queue(sqs, queues.results) == [], (
        "a result was published for a body nobody sent"
    )
    assert await queue_depth(sqs, queues.jobs) == (0, len(_INVALID_JOBS)), (
        "a refused body was deleted"
    )

    # Nothing was fetched, and nothing was recorded: there is no job to key a row
    # by, and no reference should have been built out of a body that never parsed.
    assert storage.references == []
    async with session_factory() as session:
        assert await session.scalar(select(ProcessedJob).limit(1)) is None
