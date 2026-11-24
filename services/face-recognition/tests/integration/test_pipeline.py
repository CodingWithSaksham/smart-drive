"""The asynchronous path as a whole: what one delivery leaves behind.

Every unit of this pipeline already has a home — the consumer's decisions against
a fake client (``tests/unit/indexer/test_sqs.py``), the consumer against real
LocalStack (``tests/integration/test_sqs.py``), the worker as a real process
(``tests/integration/test_worker_e2e.py``), the payloads
(``tests/unit/test_contracts.py``, ``tests/unit/indexer/test_results.py``). What
none of those says is what happens when the rules meet inside one delivery, and
that is all this module adds:

* **The three polarities side by side.** One poll carries a job whose photo is
  gone, a body that never parsed, and a job whose storage answered 503 — and each
  message leaves the queue in its own documented state, from the same batch,
  sharing one semaphore, one ledger and one results queue. A rule asserted alone
  can be right while the three are wrong together.
* **A terminal failure that cannot be announced.** The photo is gone (permanent)
  *and* the results queue refuses the terminal result. ``indexer/sqs.py`` states
  the rule — nothing is published, nothing is acknowledged, the ledger keeps the
  job in flight, and redrive carries the payload to the DLQ where the only
  evidence lives — and no other test drives both failures through one job.
* **The engine's own failure, through the stage that owns it.** ``InferenceError``
  carries neither a ``code`` nor a ``permanent`` (R50), so the consumer names it
  explicitly and the detection stage must hand it over untouched. Only the engine
  is doubled there: the decode, the stage and the classification are real.
* **The deployment's own two services** (the last section). The queue calls the
  worker makes and the storage read the adapter makes are exercised against the
  deployment's configured endpoint, region, queue URLs, bucket and allow-list —
  the smoke check a rollout runs — and no configured secret reaches a log record
  at the deployment's own log level. One check in that section is written so
  that a *running* stack cannot fail it: the configured results queue has a
  consumer the moment the service is up, and the check that sends to it skips,
  with its reason, when that consumer has taken the probe.
* **The faces a job leaves behind.** A job that gets as far as detecting stores
  one row per face it found, under the photograph's own ``photo_id``, before
  anything is published — so a later registration has something to be matched
  against. Two tests say that from outside the process: the rows are there when
  the job completes, and they are there when the publish that follows the write
  fails.

The storage adapter is doubled and dlib is never loaded, so this module needs
neither production credentials nor a real user photo; the tests that decode
anything use the committed portrait, and only so the real stage — the engine's
failure in one, the faces a job stores in another — runs with real bytes in it.

Rows are the other hazard. ``nearest_users`` applies ``LIMIT k`` inside the
query, so a vector left in ``user_face_embeddings`` by an earlier run crowds a
later one out of its own neighbours — measured, not assumed. No test here writes
a user embedding, and all three tables are emptied before each one. The smoke
check's row is deleted by primary key together with the probe message it
belongs to; the one path where it is deliberately kept instead is the walk's
cleanup, which says why and what it costs.
"""

from __future__ import annotations

import asyncio
import json
import logging
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import uuid4

import aiobotocore.session
import numpy as np
import pytest
from botocore.exceptions import ClientError
from conftest import build_schema_from_scratch, create_queue, drain_queue, queue_depth
from pydantic import SecretStr
from sqlalchemy import delete, func, select, text

from config import Config, config
from database.models import EventFace, JobStatus, ProcessedJob
from database.repositories import claim_job, mark_job_completed
from database.session import create_engine, create_session_factory
from indexer import sqs as indexer_sqs
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceEngine, InferenceError
from indexer.results import publish_result
from indexer.sqs import JobConsumer, SqsResultPublisher
from s3.storage import ObjectNotFound, S3Storage, TransientStorageError
from schemas.messages import SCHEMA_VERSION, JobMessage, parse_results_queue_message

if TYPE_CHECKING:
    from collections.abc import AsyncIterator

    from sqlalchemy.ext.asyncio import AsyncEngine

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]
PORTRAIT = SERVICE_ROOT / "tests" / "data" / "sample_face.jpg"

# LocalStack's endpoint. The credentials are sentinels: LocalStack accepts
# anything, and reading the developer's real ones would make this suite depend on
# what their shell happens to hold. They are distinctive strings, because the
# deployment smoke check searches the records this run produces for them.
_ENDPOINT = "http://localhost:4566"
_SMOKE_KEY_ID = "smoke-key-id"
_SMOKE_APPLICATION_KEY = "smoke-application-key"
_AWS_KWARGS = {
    "region_name": "us-east-1",
    "endpoint_url": _ENDPOINT,
    "aws_access_key_id": _SMOKE_KEY_ID,
    "aws_secret_access_key": _SMOKE_APPLICATION_KEY,
}

_BUCKET = "smartdrive-event-photos"

# The visibility timeout the tests that provoke a redelivery run with. Short
# because it is also the window after which the consumer presumes a claim
# abandoned, so a second delivery can be provoked in about a second.
_VISIBILITY_SECONDS = 1
_MAX_RECEIVE_COUNT = 2

# The redrive policy the deployment's job queue has to carry, and the maximum
# this stack provisions it with — the same name and value CI's provisioning step
# uses, so neither depends on which of the two ran first. Five attempts is a
# deployment's choice; what the consumer's last-delivery rule needs is that a
# positive maximum exists at all.
_DEPLOYMENT_MAX_RECEIVE_COUNT = 5

# How the smoke check waits for a probe message to come back after a failed run,
# and why it waits rather than polls. Measured: a message the consumer received
# is invisible for the timeout *the receive was made with* —
# ``sqs_visibility_timeout_seconds``, not the queue's own default — and
# LocalStack makes it visible again about a second after that, which is what the
# margin covers. The attempts are what is left after that wait: a receive costs
# the message it returns a delivery attempt, so polling the deployment's queue
# for a minute could spend a stranger's redrive budget.
_PROBE_RECOVERY_MARGIN_SECONDS = 15.0
_PROBE_RECOVERY_ATTEMPTS = 5

# How long the results-queue reachability check waits for its own probe to come
# back before it reports the queue as having a consumer. Long enough that a
# consumer slower than this test is still caught, short enough that a developer
# running the suite against a live stack is not left waiting on a check that is
# about to skip; a probe published to a queue with nothing attached is there on
# the first read.
_RESULTS_READBACK_SECONDS = 8.0


def _job(**overrides: Any) -> JobMessage:
    """A fresh, well-formed job message; a test that varies a field names it."""
    event_id = str(uuid4())
    photo_id = str(uuid4())
    values: dict[str, Any] = {
        "message_type": "job",
        "schema_version": SCHEMA_VERSION,
        "job_key": f"evt:{event_id}/photo:{photo_id}",
        "event_id": event_id,
        "photo_id": photo_id,
        "bucket": _BUCKET,
        "object_key": f"events/{event_id}/{photo_id}.jpg",
        "enqueued_at": 1730000000,
    }
    values.update(overrides)
    return JobMessage(**values)


def _reference(job: JobMessage) -> str:
    """The ``s3://bucket/key`` the consumer builds for ``job``, spelled the same way."""
    return f"s3://{job.bucket}/{job.object_key}"


@dataclass(frozen=True)
class Queues:
    """The three queues one test runs against."""

    jobs: str
    results: str
    dead_letters: str


# ── Doubles ───────────────────────────────────────────────────────────────────


@dataclass
class StubStorage:
    """Object storage, doubled: the bytes, or the failure per reference.

    Keyed by reference rather than by one field, because the batch test hands the
    consumer three jobs at once and the interesting part is that they cannot all
    fail the same way.
    """

    image: bytes = b"\xff\xd8\xff\xe0the bytes of a photo"
    failures: dict[str, BaseException] = field(default_factory=dict)
    references: list[str] = field(default_factory=list)

    async def download_image(self, storage_reference: str) -> bytes:
        self.references.append(storage_reference)
        failure = self.failures.get(storage_reference)
        if failure is not None:
            raise failure
        return self.image


@dataclass
class StubEngine(InferenceEngine):
    """The engine boundary, answering with faces or with a failure instead of dlib.

    A real engine minus the model, so the *stage* above it runs for real: the
    bytes are decoded, the raster is built, and whatever this returns or raises
    comes out of ``detect_faces`` — the path the classification has to survive.
    No faces is the default, because most tests here are about what happens to
    the message rather than about what was in the photograph.
    """

    failure: BaseException | None = None
    faces: list[DetectedFace] = field(default_factory=list)

    def __post_init__(self) -> None:
        super().__init__()

    def initialize(self) -> None:
        """A no-op: the process's own engine is the one that loads the model."""

    def detect(self, image: Any) -> list[DetectedFace]:
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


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
    """Every test starts with no rows, whichever fixtures it asks for.

    All three tables: a ``processed_jobs`` row left by another test would turn
    this one's delivery into a duplicate, an embedding left by another module
    would make the index "incompatible" rather than empty, and a stored event
    face left behind by another test would be read back as this one's. Either
    way the test would be asserting about someone else's data.
    """
    async with create_session_factory(engine)() as session:
        await session.execute(text("TRUNCATE processed_jobs, user_face_embeddings, event_faces"))
        await session.commit()


@pytest.fixture
def session_factory(engine: AsyncEngine) -> Any:
    return create_session_factory(engine)


async def _row(session_factory: Any, job_key: str) -> ProcessedJob | None:
    """The ledger's row for ``job_key``, read on a session of its own."""
    async with session_factory() as session:
        return await session.scalar(select(ProcessedJob).where(ProcessedJob.job_key == job_key))


# ── The queues ────────────────────────────────────────────────────────────────


@pytest.fixture
async def sqs() -> AsyncIterator[Any]:
    """A client onto LocalStack, closed when the test ends."""
    aws_session = aiobotocore.session.get_session()
    async with aws_session.create_client("sqs", **_AWS_KWARGS) as client:
        yield client


@pytest.fixture
async def s3() -> AsyncIterator[Any]:
    """An S3 client onto LocalStack's storage, closed when the test ends."""
    aws_session = aiobotocore.session.get_session()
    async with aws_session.create_client("s3", **_AWS_KWARGS) as client:
        yield client


@pytest.fixture
async def queues(sqs: Any) -> AsyncIterator[Queues]:
    """A job queue with a DLQ, and a results queue, created for this test alone.

    Unique names and a teardown delete: the LocalStack volume survives between
    runs, and a queue left behind with different attributes would make this suite
    depend on what a previous one configured.
    """
    name = f"pipeline-{uuid4().hex[:12]}"
    dead_letters = await create_queue(sqs, f"{name}-dlq")
    arn = (await sqs.get_queue_attributes(QueueUrl=dead_letters, AttributeNames=["QueueArn"]))[
        "Attributes"
    ]["QueueArn"]
    policy = json.dumps({"deadLetterTargetArn": arn, "maxReceiveCount": str(_MAX_RECEIVE_COUNT)})
    jobs = await create_queue(
        sqs,
        name,
        attributes={"VisibilityTimeout": str(_VISIBILITY_SECONDS), "RedrivePolicy": policy},
    )
    results = await create_queue(sqs, f"{name}-results")

    yield Queues(jobs=jobs, results=results, dead_letters=dead_letters)

    for url in (jobs, results, dead_letters):
        await sqs.delete_queue(QueueUrl=url)


async def _await_messages(sqs: Any, queue: str, *, timeout: float = 8.0) -> list[dict[str, Any]]:
    """The first non-empty read of ``queue``, or nothing when the wait runs out.

    The whole batch is kept rather than its first message: a rule that says "one
    result" is only asserted by a read that could have returned two.
    """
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


async def _await_dead_letter(
    sqs: Any, queues: Queues, *, timeout: float = 12.0
) -> dict[str, Any] | None:
    """The message redrive carries to the DLQ, waited for while driving the source.

    SQS decides whether a message has been received too often when it *receives*
    it, so waiting on the DLQ alone waits forever; each pass here checks the DLQ
    and then makes another receive attempt with no visibility.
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
def consumer_factory(sqs: Any, session_factory: Any) -> Any:
    """Build a consumer over this test's client, ledger and engine double."""

    def build(*, settings: Config, storage: StubStorage, engine: Any = None) -> JobConsumer:
        return JobConsumer(
            client=sqs,
            settings=settings,
            storage=storage,
            engine=StubEngine() if engine is None else engine,
            session_factory=session_factory,
        )

    return build


# ── The three polarities in one batch ─────────────────────────────────────────


async def test_one_batch_settles_each_polarity_its_own_way(
    sqs: Any,
    queues: Queues,
    consumer_factory: Any,
    settings: Config,
    session_factory: Any,
) -> None:
    """Three messages, one delivery, three documented outcomes — at the same time.

    A job whose object is gone (parsed, permanent) must publish a terminal result
    and be acknowledged; a body that never parsed must publish nothing and be
    left for redrive; a job whose storage answered 503 (parsed, transient) must
    do neither. Each rule has a test of its own elsewhere; what is asserted here
    is that they do not interfere — the batch shares one semaphore, one ledger and
    one results queue, and a single wrong branch would settle one message like
    another.

    The storage double is what tells them apart, and what it was *not* asked for
    matters too: the unparseable body never reaches object storage, because the
    contract is read before anything is fetched.
    """
    gone, flaky = _job(), _job()
    rubbish = "this is not a job at all"
    storage = StubStorage(
        failures={
            _reference(gone): ObjectNotFound("gone"),
            _reference(flaky): TransientStorageError("b2 said 503"),
        }
    )
    consumer = consumer_factory(settings=settings, storage=storage)

    for body in (gone.model_dump_json(), rubbish, flaky.model_dump_json()):
        await sqs.send_message(QueueUrl=queues.jobs, MessageBody=body)

    assert await consumer.poll_once() == 3

    # One result, for the one message that was worth telling Events about — and
    # it says what happened, correlated with the job it answered.
    messages = await _await_messages(sqs, queues.results)
    assert len(messages) == 1, f"a result was published for a job that deserved none: {messages}"
    result = parse_results_queue_message(messages[0]["Body"])
    assert (result.job_key, result.event_id, result.photo_id) == (
        gone.job_key,
        gone.event_id,
        gone.photo_id,
    )
    assert result.status == "failed"
    assert result.error == "object_not_found"

    # The other two are still on the queue, invisible and undeleted: nothing was
    # acknowledged for either.
    assert await queue_depth(sqs, queues.jobs) == (0, 2)

    # The ledger says the same: terminal for the one that published, in flight for
    # the one being retried, nothing at all for the body that never became a job.
    done = await _row(session_factory, gone.job_key)
    assert done is not None, "a job whose failure was published has no ledger row"
    assert done.status is JobStatus.FAILED
    assert done.result_id == messages[0]["MessageId"]
    in_flight = await _row(session_factory, flaky.job_key)
    assert in_flight is not None, "a retried job has no claim on the ledger"
    assert in_flight.status is JobStatus.PROCESSING
    async with session_factory() as session:
        assert await session.scalar(select(func.count()).select_from(ProcessedJob)) == 2

    assert consumer.counters.published == 1
    assert consumer.counters.refused == 1
    assert consumer.counters.retried == 1
    assert consumer.counters.duplicates == 0
    assert sorted(storage.references) == sorted([_reference(gone), _reference(flaky)])


# ── A terminal failure nobody can be told about ───────────────────────────────


async def test_a_terminal_failure_that_cannot_be_announced_goes_to_the_dlq(
    sqs: Any,
    queues: Queues,
    consumer_factory: Any,
    settings: Config,
    session_factory: Any,
) -> None:
    """Two failures in one job: the photo is gone, and so is the way to report it.

    The object is missing, which is permanent, so the consumer owes Events a
    terminal result. The results queue it would publish through does not exist,
    so the channel that would carry that result is the one that is broken — and
    ``indexer/sqs.py`` says what happens then: nothing is published, nothing is
    acknowledged, the ledger keeps the job in flight rather than claiming a result
    exists, and redrive carries the payload to the DLQ. The DLQ is the only place
    this job's outcome is visible from, which is exactly why the message must not
    be deleted and the row must not say "failed".
    """
    missing = f"{_ENDPOINT}/000000000000/gone-{uuid4().hex[:12]}"
    settings = settings.model_copy(update={"sqs_results_queue_url": missing})
    storage = StubStorage()
    job = _job()
    storage.failures[_reference(job)] = ObjectNotFound("gone")
    consumer = consumer_factory(settings=settings, storage=storage)

    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=job.model_dump_json())

    assert await consumer.poll_once() == 1

    # Nothing was announced anywhere, and the message is still this delivery's:
    # received, invisible and undeleted, which is the state redrive acts on.
    assert await drain_queue(sqs, queues.results) == []
    assert await queue_depth(sqs, queues.jobs) == (0, 1)
    assert consumer.counters.published == 0
    assert consumer.counters.retried == 1, "a result that could not be sent is retried, not refused"
    row = await _row(session_factory, job.job_key)
    assert row is not None
    assert row.status is JobStatus.PROCESSING, (
        "the ledger says failed for a job whose failure was never published"
    )

    # The delivery redrive will not repeat is the one that counts the DLQ event;
    # the message stays for redrive either way, so the row is still in flight.
    await _poll_until_delivered(consumer, _MAX_RECEIVE_COUNT)

    assert consumer.counters.dlq_events == 1
    assert await drain_queue(sqs, queues.results) == []
    retried_row = await _row(session_factory, job.job_key)
    assert retried_row is not None
    assert retried_row.status is JobStatus.PROCESSING

    arrived = await _await_dead_letter(sqs, queues)
    assert arrived is not None, "the message never reached the dead-letter queue"
    assert arrived["Body"] == job.model_dump_json(), "the DLQ kept something other than the job"
    assert await queue_depth(sqs, queues.jobs) == (0, 0)


# ── The engine's own failure, through the real stage ──────────────────────────


async def test_an_inference_failure_is_retried_and_its_code_is_published_last(
    sqs: Any,
    queues: Queues,
    consumer_factory: Any,
    settings: Config,
    session_factory: Any,
) -> None:
    """``InferenceError`` is the one failure this service names rather than types.

    It carries neither a ``code`` nor a ``permanent`` (R50), and it is raised by
    the engine while the detection stage is running — not by the stage. So this
    test runs the real stage over the real portrait with only the engine doubled:
    the decode and the raster are real, the failure comes out of the engine, and
    the consumer is the one that has to give it a code and a polarity. A
    worker-side failure is transient, so the first delivery is simply retried; the
    delivery redrive will not repeat publishes that code, and the message is still
    left for the DLQ so the payload that caused it survives.
    """
    # The committed portrait, so the real decode has real bytes to work on. The
    # engine fails before anything looks at the raster it produced.
    storage = StubStorage(image=PORTRAIT.read_bytes())
    consumer = consumer_factory(
        settings=settings,
        storage=storage,
        engine=StubEngine(failure=InferenceError("dlib raised on this worker")),
    )
    job = _job()
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=job.model_dump_json())

    assert await consumer.poll_once() == 1

    assert await drain_queue(sqs, queues.results) == []
    assert await queue_depth(sqs, queues.jobs) == (0, 1)
    assert consumer.counters.retried == 1
    row = await _row(session_factory, job.job_key)
    assert row is not None
    assert row.status is JobStatus.PROCESSING

    await _poll_until_delivered(consumer, _MAX_RECEIVE_COUNT)

    messages = await _await_messages(sqs, queues.results)
    assert len(messages) == 1, "the last delivery published no single terminal result"
    result = parse_results_queue_message(messages[0]["Body"])
    assert result.status == "failed"
    # The code, not a generic one: without the consumer's explicit arm this would
    # be "unclassified_error", which tells an operator nothing about the model.
    assert result.error == "inference_error"
    assert result.faces_detected == 0, "the failure happened before a face was counted"
    assert result.matches == []

    terminal = await _row(session_factory, job.job_key)
    assert terminal is not None
    assert terminal.status is JobStatus.FAILED
    assert terminal.result_id == messages[0]["MessageId"]
    assert consumer.counters.dlq_events == 1
    assert await queue_depth(sqs, queues.jobs) == (0, 1), "the evidence must stay for redrive"
    assert await _await_dead_letter(sqs, queues) is not None


# ── The faces a job leaves behind ─────────────────────────────────────────────


def _unit_vector(axis: int) -> np.ndarray:
    """An L2-normalised 128-d vector: dlib-shaped, and the width the column takes."""
    vector = np.zeros(EMBEDDING_DIM, dtype=np.float32)
    vector[axis] = 1.0
    return vector


async def _stored_faces(session_factory: Any, photo_id: str) -> list[Any]:
    """The rows one photograph has stored, read on a session of its own."""
    async with session_factory() as session:
        rows = await session.execute(
            select(
                EventFace.event_id,
                EventFace.embedding,
                EventFace.model_name,
                EventFace.model_version,
                EventFace.preprocessing_version,
            ).where(EventFace.photo_id == photo_id)
        )
        return list(rows.all())


async def test_a_processed_job_stores_one_row_per_detected_face(
    sqs: Any,
    queues: Queues,
    consumer_factory: Any,
    settings: Config,
    session_factory: Any,
) -> None:
    """A job's detected faces are durable under its photograph before it is done.

    Detection is the only moment those vectors exist: the worker embeds each
    face, matches it against the users registered at that instant and then lets
    the photograph go, so a user who registers afterwards has nothing to be
    matched against unless the vectors outlive the job. This runs the real
    stage — the committed portrait is decoded and the raster built for real, with
    only the engine doubled — and then reads the whole table a later registration
    would: one row per face, under the job's own ``photo_id`` and ``event_id``,
    carrying the identity triple the index is queried with.

    Read after the job has been acknowledged, so what is asserted is the state a
    settled delivery left rather than a write still sitting in the session.
    """
    faces = [DetectedFace(embedding=_unit_vector(0)), DetectedFace(embedding=_unit_vector(1))]
    consumer = consumer_factory(
        settings=settings,
        storage=StubStorage(image=PORTRAIT.read_bytes()),
        engine=StubEngine(faces=faces),
    )
    job = _job()
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=job.model_dump_json())

    assert await consumer.poll_once() == 1

    messages = await _await_messages(sqs, queues.results)
    assert len(messages) == 1
    assert parse_results_queue_message(messages[0]["Body"]).faces_detected == len(faces)

    rows = await _stored_faces(session_factory, job.photo_id)
    assert len(rows) == len(faces)
    assert {row.event_id for row in rows} == {job.event_id}
    assert {row.model_name for row in rows} == {settings.face_model_name}
    assert {row.model_version for row in rows} == {settings.face_model_version}
    assert {row.preprocessing_version for row in rows} == {settings.recorded_preprocessing_version}
    # The two vectors that were detected, one row each.
    assert sorted(row.embedding[0] for row in rows) == [0.0, 1.0]

    settled = await _row(session_factory, job.job_key)
    assert settled is not None
    assert settled.status is JobStatus.COMPLETED


async def test_the_faces_are_stored_before_the_result_is_published(
    sqs: Any,
    queues: Queues,
    consumer_factory: Any,
    settings: Config,
    session_factory: Any,
) -> None:
    """A job whose result cannot be published still leaves its photograph's faces.

    The write is deliberately before the publish, and the failure provoked here
    is why: the results queue does not exist, so the job ends with nothing
    announced, nothing acknowledged and the message left for redelivery — which
    may be another attempt much later, or a redrive that never comes. A
    photograph whose faces were only stored after a successful publish is one a
    late registration can never be matched into, and nothing would record that it
    should have been.
    """
    missing = f"{_ENDPOINT}/000000000000/gone-{uuid4().hex[:12]}"
    settings = settings.model_copy(update={"sqs_results_queue_url": missing})
    faces = [DetectedFace(embedding=_unit_vector(0))]
    consumer = consumer_factory(
        settings=settings,
        storage=StubStorage(image=PORTRAIT.read_bytes()),
        engine=StubEngine(faces=faces),
    )
    job = _job()
    await sqs.send_message(QueueUrl=queues.jobs, MessageBody=job.model_dump_json())

    assert await consumer.poll_once() == 1

    assert len(await _stored_faces(session_factory, job.photo_id)) == len(faces)
    # Nothing was announced and nothing was acknowledged: the message is still
    # this delivery's, and the ledger holds the job in flight rather than done.
    assert consumer.counters.published == 0
    assert await queue_depth(sqs, queues.jobs) == (0, 1)
    row = await _row(session_factory, job.job_key)
    assert row is not None
    assert row.status is JobStatus.PROCESSING


# ── The deployment's own two services ─────────────────────────────────────────


async def _ensure_queue(client: Any, url: Any, *, attributes: dict[str, str] | None = None) -> str:
    """Create the queue ``url`` names if it is not there, and apply ``attributes``.

    Botocore's own ``create_queue`` is idempotent only while the attributes
    match: against a queue that was created earlier with different ones it is
    refused with ``QueueNameExists``. So the creation is tolerated and the
    attributes are then *set*, which lands whatever the queue's current state is
    — the same two steps a deployment performs, and the reason this is not a
    single ``create_queue`` call with ``Attributes=`` (which would leave an
    existing queue unshaped and the check below vacuous).
    """
    name = str(url).rstrip("/").rsplit("/", 1)[-1]
    try:
        await client.create_queue(QueueName=name, Attributes=attributes or {})
    except ClientError as exc:
        if exc.response.get("Error", {}).get("Code") not in {
            "QueueNameExists",
            "QueueAlreadyExists",
        }:
            raise
    if attributes:
        await client.set_queue_attributes(QueueUrl=str(url), Attributes=attributes)
    return str(url)


def _secrets_to_search_for() -> list[str]:
    """The configured values that must never reach a record, whatever else does."""
    password = config.postgres_dsn.hosts()[0].get("password")
    return [_SMOKE_KEY_ID, _SMOKE_APPLICATION_KEY] + ([str(password)] if password else [])


async def test_the_deployment_can_walk_its_own_queues(
    queues: Queues,
    session_factory: Any,
    caplog: pytest.LogCaptureFixture,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The queue surface a rollout checks, against the deployment's own settings.

    Every call is made the way ``worker.py`` makes it: the endpoint, region and
    queue URLs come from the ``config`` singleton the process builds from its
    environment, and the credentials come from botocore's chain, which is how a
    task role supplies them. The consumer and the publisher are the real ones. A
    renamed queue, a moved endpoint, a URL that lost its account id, or a
    credential the deployment does not carry all fail here, which is what a smoke
    check is for. (LocalStack does not enforce IAM, so the permissions half
    proves reachability with the configured identity rather than the contents of
    a policy; the calls themselves are exactly the worker's.)

    The two queues are provisioned first, idempotently, the same way CI's step
    does it: a smoke check that could only run against infrastructure provisioned
    by hand would be a check of the developer's shell. Provisioning is
    *administration*, not the worker's permission set — a worker role carries
    ``ReceiveMessage``, ``DeleteMessage`` and ``GetQueueAttributes`` on the job
    queue and ``SendMessage`` on the results queue, and none of the
    ``CreateQueue``/``SetQueueAttributes`` below. LocalStack has no IAM to tell
    the two identities apart, so one client does both here; what can be kept
    honest is that the walk itself makes only the worker's calls.

    The redrive policy is read before anything is written to it, because
    **without it the last-delivery rule and every DLQ outcome do not exist**: no
    delivery is ever final, a poisoned message is redelivered until retention
    expires, and nothing reaches a DLQ or an alarm. A policy that is already
    there is the deployment's and is what gets validated — overwriting it would
    leave the assertion testing what this test had just written. Only a queue
    with no policy at all gets the deployment shape filled in, which is what
    keeps this runnable against a cold stack; and what is asserted either way is
    that the consumer's own parser reads a positive maximum from it, pointing at
    a dead-letter queue that exists. An earlier version of this check asserted
    only that the attribute was a dict, which the empty string an attribute with
    no policy holds satisfies — a green light on a queue with no policy at all.

    Nothing of this test's is left behind — the ledger row it writes is deleted
    by primary key and the probe messages are taken back off both queues, one of
    them the deployment's and one this module created; the one exception, and
    what it costs, is in the cleanup's own comment.

    Where a call *lands* is the narrower residual: the walk proves the delete's
    outcome — the probe gone from the deployment's job queue — not that the
    configured URL is the one that was addressed, because a hard-coded URL
    naming the same queue would look identical from outside. Only a spy on the
    client could close that.

    Secrets: the whole walk runs at the deployment's own log level, and the
    assertions at the end are that neither the DSN's password nor the credential
    pair the process runs with appears in a single record.
    """
    caplog.set_level(logging.INFO)
    # The chain, not a literal: put the values in the environment the deployment
    # puts them in, then build the client with no credential arguments at all.
    monkeypatch.setenv("AWS_ACCESS_KEY_ID", _SMOKE_KEY_ID)
    monkeypatch.setenv("AWS_SECRET_ACCESS_KEY", _SMOKE_APPLICATION_KEY)
    monkeypatch.setenv("AWS_DEFAULT_REGION", config.sqs_region)

    aws_session = aiobotocore.session.get_session()
    endpoint = str(config.sqs_endpoint_url) if config.sqs_endpoint_url else None
    job_queue = str(config.sqs_job_queue_url)
    results_queue = str(config.sqs_results_queue_url)

    async with aws_session.create_client(
        "sqs", region_name=config.sqs_region, endpoint_url=endpoint
    ) as client:
        jobs_url = await _ensure_queue(client, job_queue)
        await _ensure_queue(client, results_queue)

        # The read the last-delivery rule rests on — a worker without
        # sqs:GetQueueAttributes would only find out when a job had already
        # failed — and the read this check validates rather than overwrites.
        attributes = await client.get_queue_attributes(
            QueueUrl=jobs_url, AttributeNames=["RedrivePolicy"]
        )
        policy = attributes.get("Attributes", {}).get("RedrivePolicy")
        if not policy:
            # A cold stack, or a deployment that never set one: fill in the
            # shape the service needs, exactly as CI's provisioning step does.
            dead_letter_url = f"{jobs_url}-dlq"
            await _ensure_queue(client, dead_letter_url)
            dead_letter_arn = (
                await client.get_queue_attributes(
                    QueueUrl=dead_letter_url, AttributeNames=["QueueArn"]
                )
            )["Attributes"]["QueueArn"]
            policy = json.dumps(
                {
                    "deadLetterTargetArn": dead_letter_arn,
                    "maxReceiveCount": str(_DEPLOYMENT_MAX_RECEIVE_COUNT),
                }
            )
            await client.set_queue_attributes(
                QueueUrl=jobs_url, Attributes={"RedrivePolicy": policy}
            )

        # Parsed with the consumer's own parser, so what is asserted is that the
        # rule can work — a positive maximum this service reads — and not merely
        # that some attribute is present.
        maximum = indexer_sqs._max_receive_count(policy)
        assert maximum is not None and maximum >= 1, (
            f"the last-delivery rule cannot read a positive maximum from this policy: {policy}"
        )
        dead_letter_name = json.loads(policy)["deadLetterTargetArn"].rsplit(":", 1)[-1]
        queue_names = {
            url.rstrip("/").rsplit("/", 1)[-1]
            for url in (await client.list_queues()).get("QueueUrls", [])
        }
        assert dead_letter_name in queue_names, (
            f"the policy names a dead-letter queue that does not exist: {dead_letter_name}"
        )

        consumer = JobConsumer(
            client=client,
            settings=config,
            storage=StubStorage(),
            engine=StubEngine(),
            session_factory=session_factory,
        )

        # Receive, claim, read the policy and acknowledge — without running the
        # pipeline: the job is already terminal in this test's ledger, so the
        # delivery is a duplicate and the consumer's only work is the delete. The
        # queue's own counts are what say the delete landed, and they are read
        # before and after so a probe left *invisible* — received, then not
        # acknowledged, which a visible-only read cannot see — is still caught.
        baseline = await queue_depth(client, jobs_url)
        settled = _job()
        async with session_factory() as session:
            assert await claim_job(
                session,
                settled.job_key,
                settled.event_id,
                settled.photo_id,
                stale_after_seconds=60,
            )
            await mark_job_completed(session, settled.job_key, result_id="smoke-probe")
        sent = False
        try:
            await client.send_message(QueueUrl=jobs_url, MessageBody=settled.model_dump_json())
            sent = True

            await consumer.poll_once()

            assert consumer.counters.duplicates == 1, (
                f"the deployment's job queue answered nothing the consumer recognised "
                f"({consumer.counters})"
            )
            left = await drain_queue(client, jobs_url, VisibilityTimeout=0)
            assert all(settled.job_key not in message["Body"] for message in left), (
                "the acknowledged probe is still on the deployment's job queue"
            )
            visible, invisible = await queue_depth(client, jobs_url)
            assert visible <= baseline[0] and invisible <= baseline[1], (
                f"the probe left something on the deployment's job queue: "
                f"{(visible, invisible)} against a baseline of {baseline}"
            )

            # Send, through the same publisher the worker uses, and read it back —
            # the direction Events depends on. The claim stated here is that the
            # *publisher* is correct, so it is made on this test's own results
            # queue, where nothing else is listening. The configured queue has a
            # consumer in any stack that is up — the event-service long-polls it,
            # refuses a body it cannot read as a result, and takes the message
            # before this test can — so a read-back over there states something
            # about who is attached rather than about this code. That half is the
            # separate reachability test below, which skips when it cannot see.
            probe = _job()
            await publish_result(
                probe,
                publisher=SqsResultPublisher(client=client, queue_url=queues.results),
                faces_detected=0,
            )
            delivered = [
                message
                for message in await _await_messages(client, queues.results)
                if probe.job_key in message["Body"]
            ]
            assert delivered, "a published result did not come back off a queue of this test's own"
            published = parse_results_queue_message(delivered[0]["Body"])
            assert published.job_key == probe.job_key
            await client.delete_message(
                QueueUrl=queues.results, ReceiptHandle=delivered[0]["ReceiptHandle"]
            )
        finally:
            # Leave both surfaces as they were found, whether the walk above
            # passed or failed — and in the order that keeps them consistent,
            # because the pairing is the ledger's whole point. A row deleted
            # while its message can still be delivered is a probe the
            # deployment's own worker would run as a real job, and a row kept
            # while nothing is left to redeliver is litter in the deployment's
            # ledger. So the message is taken back first, and the row goes once
            # nothing of the probe can be delivered again.
            #
            # Most failing paths need no look at the queue at all: either the
            # probe never went out, or the consumer acknowledged it and its
            # delete was not refused — ``retried`` is what ``_delete`` bumps when
            # the queue turns it down.
            taken_back = not sent or (
                consumer.counters.duplicates == 1 and consumer.counters.retried == 0
            )
            if not taken_back:
                # Otherwise the walk failed between the receive and the
                # acknowledgement, so the message is invisible for the rest of
                # the visibility timeout the consumer received it with. That
                # window is waited out *before* looking rather than polled
                # through: every receive hands the queue a delivery attempt, and
                # one of them can land on a message that is not this test's — a
                # loop that polls the deployment's queue for a minute could spend
                # a stranger's redrive budget for it. What is left is a handful of
                # looks, and only on a failing run.
                await asyncio.sleep(
                    config.sqs_visibility_timeout_seconds + _PROBE_RECOVERY_MARGIN_SECONDS
                )
                for _ in range(_PROBE_RECOVERY_ATTEMPTS):
                    in_flight = [
                        message
                        for message in await drain_queue(client, jobs_url, VisibilityTimeout=0)
                        if settled.job_key in message["Body"]
                    ]
                    if in_flight:
                        for message in in_flight:
                            await client.delete_message(
                                QueueUrl=jobs_url, ReceiptHandle=message["ReceiptHandle"]
                            )
                        taken_back = True
                        break
                    await asyncio.sleep(1)
            # If the queue never handed it back the row stays, deliberately: it is
            # then the one thing keeping a redelivery a duplicate rather than a
            # job for the deployment's worker.
            if taken_back:
                async with session_factory() as session:
                    await session.execute(
                        delete(ProcessedJob).where(ProcessedJob.job_key == settled.job_key)
                    )
                    await session.commit()

    for secret in _secrets_to_search_for():
        assert secret not in caplog.text, f"a configured secret reached a log record: {secret}"


async def test_the_deployment_can_reach_its_own_results_queue(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The configured results queue resolves and takes a message — and who else is attached decides the rest.

    The other half of what the walk above checks, and it stays on the URL the
    deployment configures: a renamed queue, a URL that lost its account id, or an
    endpoint that moved all have to fail somewhere, and the results queue is
    written to rather than read from, so a check of it is a check of
    ``SendMessage``. That much is deterministic, and what follows it is not. A
    stack that is up has the event-service consumer long-polling this same
    queue; the consumer refuses a body it cannot read as a result, which this
    probe is — it is a job message published to the results queue — and takes it
    off the queue before this test can read it back. Measured with the stack up:
    the probe was taken, the read came back empty, and the publisher's
    correctness was being reported as a failure of the deployment's own consumer.

    So the claims are split. The publisher's half — send, receive, parse back —
    is asserted in the walk above, on a queue this module created and nothing
    else is attached to. Here the queue resolves, the probe is published through
    the same publisher the worker uses, and if it is not there to read back the
    test *skips* and says what it saw: that is a statement about a consumer, not
    about this code, and a skip is the honest way to make it. What it deliberately
    does not do is skip the whole walk whenever a stack is up, which would remove
    the coverage exactly where the deployment is most real.
    """
    monkeypatch.setenv("AWS_ACCESS_KEY_ID", _SMOKE_KEY_ID)
    monkeypatch.setenv("AWS_SECRET_ACCESS_KEY", _SMOKE_APPLICATION_KEY)
    monkeypatch.setenv("AWS_DEFAULT_REGION", config.sqs_region)

    aws_session = aiobotocore.session.get_session()
    endpoint = str(config.sqs_endpoint_url) if config.sqs_endpoint_url else None
    results_queue = str(config.sqs_results_queue_url)

    async with aws_session.create_client(
        "sqs", region_name=config.sqs_region, endpoint_url=endpoint
    ) as client:
        await _ensure_queue(client, results_queue)
        # The queue's own answer, before anything is sent: an ARN that names the
        # queue the URL names, which is the part of this check a consumer cannot
        # take away from it.
        attributes = await client.get_queue_attributes(
            QueueUrl=results_queue, AttributeNames=["QueueArn"]
        )
        arn = attributes["Attributes"]["QueueArn"]
        assert arn.rsplit(":", 1)[-1] == results_queue.rstrip("/").rsplit("/", 1)[-1], (
            f"the configured results queue URL resolves to another queue: {arn}"
        )

        probe = _job()
        await publish_result(
            probe,
            publisher=SqsResultPublisher(client=client, queue_url=results_queue),
            faces_detected=0,
        )
        # Read *this* probe back, rather than the first message the queue hands
        # over: this queue is not this test's own, so it can hold anything from
        # earlier — a probe a previous run left behind, a result a neighbour
        # published — and a read that stopped at the first of those would call
        # the queue busy without ever looking for its own message. Each read
        # takes what it returns with no visibility timeout, so what is not this
        # probe is not hidden from anyone else by this test having looked at it.
        deadline = time.monotonic() + _RESULTS_READBACK_SECONDS
        delivered: list[dict[str, Any]] = []
        while not delivered and time.monotonic() < deadline:
            delivered = [
                message
                for message in await drain_queue(client, results_queue, VisibilityTimeout=0)
                if probe.job_key in message["Body"]
            ]
            if not delivered:
                await asyncio.sleep(0.2)

        if not delivered:
            visible, invisible = await queue_depth(client, results_queue)
            pytest.skip(
                f"the configured results queue ({results_queue}) did not give the probe back "
                f"within {_RESULTS_READBACK_SECONDS:.0f}s, so a visible result was not "
                f"observed — what a consumer takes and what a queue still holding an earlier "
                f"receive both look like from here (visible={visible}, invisible={invisible})"
            )

        published = parse_results_queue_message(delivered[0]["Body"])
        assert published.job_key == probe.job_key
        await client.delete_message(
            QueueUrl=results_queue, ReceiptHandle=delivered[0]["ReceiptHandle"]
        )


async def test_the_deployment_can_read_its_own_bucket_and_logs_no_secret(
    s3: Any,
    caplog: pytest.LogCaptureFixture,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The storage surface, exercised through the adapter the worker builds.

    The bucket, the allow-list and the credential pair are the deployment's own;
    the endpoint is the one substitution a test stack always makes — the
    deployment's ``b2_endpoint_url`` is a real Backblaze host, and this run serves
    storage locally, which is what ``docker-compose.test.yml`` does for every
    other suite. What is checked is the half a rollout cannot check by reading
    configuration: that this bucket, with this credential pair, is actually
    readable — and that a key which is not there is classified as permanent,
    because a worker that retried a missing object forever would never let
    redrive collect it.

    There is no "the bucket" setting to check against a name here, on purpose:
    the allow-list is the only thing that decides which buckets this service may
    read, so every entry in it is exercised — one bucket for this stack, and a
    deployment that allows several gets each of them checked rather than one
    checked and the rest assumed. An earlier version of this check compared the
    allow-list with a second, required bucket setting — one that nothing in the
    service ever read, and which could therefore only ever disagree with the
    control that matters.

    The adapter's own logging is pinned by its unit tests; what is asserted here
    is that the *configured* secrets stay out of the records the deployment's own
    log level would carry.
    """
    caplog.set_level(logging.INFO)

    # The deployment's configuration with this stack's storage endpoint, which is
    # the only value a local run redirects. Everything the adapter is allowed to
    # read — the bucket and the allow-list — is the deployment's.
    redirected = Config(
        **{
            **config.model_dump(),
            "b2_endpoint_url": _ENDPOINT,
            "b2_region": "us-east-1",
            "b2_access_key_id": _SMOKE_KEY_ID,
            "b2_secret_access_key": SecretStr(_SMOKE_APPLICATION_KEY),
        }
    )
    monkeypatch.setattr("s3.storage.config", redirected)

    # Every entry, because a bucket the service is allowed to read is a bucket it
    # must be able to read: one that is allowed but unprobed is the case a
    # rollout would find out about in production.
    #
    # The cap is the deployment's, read from the same settings object as the
    # endpoint above: this walk exists to validate the deployment's own policy,
    # and an adapter built on a literal would validate that literal instead of
    # whatever this run set `MAX_IMAGE_SIZE_MB` to.
    storage = S3Storage(max_size_bytes=config.max_image_size_bytes)
    for bucket in config.s3_allowed_buckets:
        try:
            await s3.create_bucket(Bucket=bucket)
        except ClientError as exc:
            if exc.response.get("Error", {}).get("Code") not in {
                "BucketAlreadyOwnedByYou",
                "BucketAlreadyExists",
            }:
                raise

        key = f"smoke/{uuid4().hex}.bin"
        payload = b"a smoke check's own bytes"
        await s3.put_object(Bucket=bucket, Key=key, Body=payload)
        try:
            assert await storage.download_image(f"s3://{bucket}/{key}") == payload

            with pytest.raises(ObjectNotFound):
                await storage.download_image(f"s3://{bucket}/smoke/missing-{uuid4().hex}.bin")
        finally:
            await s3.delete_object(Bucket=bucket, Key=key)

    # The adapter keeps one client for as long as it is used, so a test that
    # built one gives it back: the client owns an aiohttp session, and leaving
    # it open would leave connections to LocalStack alive past this module.
    await storage.aclose()

    for secret in _secrets_to_search_for():
        assert secret not in caplog.text, f"a configured secret reached a log record: {secret}"
