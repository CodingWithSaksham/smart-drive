"""The worker entrypoint, end to end: one real process against real services.

Everything else in this suite tests a component with its neighbours doubled.
This module runs ``python worker.py`` as a child process, and every collaborator
in the chain is the real one: the real dlib model over the committed portrait,
the real :class:`~s3.storage.S3Storage` reading a real object out of LocalStack's
S3, the real :class:`~indexer.sqs.JobConsumer` against a real SQS queue, and the
real PostgreSQL ledger. Nothing between the queue message and the result is a
stand-in, which is the only way "the pieces work together" can be claimed.

**A child process rather than an in-process call, for three reasons.** The two
things this task is really about are the process's own: a signal handler and an
exit code. ``asyncio.run(main())`` builds the singletons from the environment the
process was handed, so pointing the worker at this test's queues and at
LocalStack is done by that environment — ``s3/storage.py`` reads the module-level
``config`` at call time, and in the child that singleton *is* the one its
environment produced. No monkeypatching of another module's globals is needed,
and no test-only seam is introduced into the entrypoint to reach it. The price is
that the child is a black box observed from outside — through the queues, the
database, its exit code and its log — which is also the vantage point a
deployment has.

**The four claims, one test each.** A real photo flows from the bucket through
the model to the results queue and the job's message is acknowledged only after
its result is published. A job whose result never left is never acknowledged:
its message is still on the queue afterwards, which is the one form of the
"never delete before publishing" rule an outside observer can see. A signal that
arrives mid-flight leaves the in-flight job's message undeleted on the queue, and
the batch in hand finishes before the process leaves. A model that will not load
exits non-zero *without taking the job* — the message is untouched, which the
receive count proves.

**What "undeleted" is measured as, and at which moment.** SQS reports a queue's
visible and invisible counts, and they separate the three states a message can be
in: waiting (visible), received and unacknowledged (invisible), gone (neither).
An in-flight job's message is the invisible case — it has been received, no
result exists for it yet, and nothing has been acknowledged. That is the state
this module asserts *at the instant of the signal*. Once the batch finishes, the
message is deleted, because the job it carried was processed; the delete follows
the publish, never precedes it. Reading the brief's sentence as an end state
after a graceful shutdown would require the opposite, and it would contradict
both the consumer's contract (``JobConsumer.run``: the batch in hand completes)
and ``docs/readiness.md``; what the entrypoint must never do is acknowledge a job
it did not process, and that is the property pinned here.

**The jitter count is raised, and nothing else is.** ``num_jitters`` is the one
setting that widens the in-flight window without changing a single thing about
the path under test: 50 jitters make a job take seconds instead of the ~0.2 s a
single jitter needs, so "the signal arrives mid-flight" is an observed fact
rather than a race that usually lands the right way. The setting is real
configuration read from the environment like every other, and the seeded vector
is the engine's own output under the same setting, so both sides of the cosine
comparison come from one pipeline.

LocalStack must serve **S3** for this module (``docker-compose.test.yml`` lists
``sqs,s3``); the bucket is created here, and what a test writes — the object it
uploads and the rows behind them — is removed when the test ends. The schema is
brought to head without being dropped, and every row this module writes is keyed
by a fresh uuid, so it neither depends on nor disturbs what another suite left in
the database.
"""

from __future__ import annotations

import asyncio
import json
import os
import signal
import sys
import time
from contextlib import asynccontextmanager
from dataclasses import dataclass
from pathlib import Path
from typing import TYPE_CHECKING, Any
from uuid import UUID, uuid4

import aiobotocore.session
import cv2
import numpy as np
import pytest
from alembic import command
from alembic.config import Config as AlembicConfig
from botocore.exceptions import ClientError
from sqlalchemy import delete, select

from config import config
from database.models import JobStatus, ProcessedJob, UserFaceEmbedding
from database.repositories import upsert_embedding
from database.session import create_engine, create_session_factory
from indexer.inference import InferenceEngine
from schemas.messages import SCHEMA_VERSION, JobMessage, parse_result_message

if TYPE_CHECKING:
    from collections.abc import AsyncIterator

    from sqlalchemy.ext.asyncio import AsyncSession

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]
ARTIFACT = SERVICE_ROOT / "tests" / "data" / "sample_face.jpg"

# LocalStack's endpoint, in the shape the SQS suite already uses. The
# credentials are sentinels: LocalStack accepts anything, and reading the
# developer's real ones would make this suite depend on what their shell holds.
_ENDPOINT = "http://localhost:4566"
_AWS_KWARGS = {
    "region_name": "us-east-1",
    "endpoint_url": _ENDPOINT,
    "aws_access_key_id": "test",
    "aws_secret_access_key": "test",
}

# The bucket the seeded job message names, and the only one the child's
# allow-list carries, so a message naming anything else is refused by the repo.
_BUCKET = "smartdrive-event-photos"

# Raised from the model's default of 1 so a job takes seconds. See the module
# docstring: it is the one knob that widens the in-flight window and changes
# nothing about the path.
_JITTERS = 50

# What the child worker will record and query with: this process's settings with
# the jitter count the child's environment carries. The identity a row is written
# under includes that count, so seeding the index from the wrong object would put
# the row and the worker's query on two different identities — and the job would
# fail with ``incompatible_vector`` rather than match.
_CHILD_SETTINGS = config.model_copy(update={"num_jitters": _JITTERS})

# The visibility timeout the queue and the child are both given. It is also the
# window after which the consumer presumes a claim abandoned, so the two must
# agree — and it has to outlast the job, or the message could be redelivered
# while the worker is still inside it.
_VISIBILITY_SECONDS = 30

# A child that hangs must fail the test rather than wedge the suite. Both bounds
# are about ten times what the real thing takes — loading the model is ~1.5 s and
# the job ~2.5 s at 50 jitters — so a worker that has stopped doing its job is
# reported in under a minute instead of holding the suite open.
_WORKER_TIMEOUT = 45.0
# How long to wait for something to appear on a queue that a worker is filling.
_QUEUE_TIMEOUT = 45.0
# What the pipeline itself takes before its publish is attempted — the job
# measured at ~2.5 s with 50 jitters, with room for a loaded machine.
_PIPELINE_SECONDS = 8.0


@dataclass(frozen=True)
class Clients:
    """The two LocalStack clients one test drives: the queues and the bucket."""

    sqs: Any
    s3: Any


@dataclass(frozen=True)
class Queues:
    """The job and results queues this test created, and will delete."""

    jobs: str
    results: str


# ── The fixture the child is handed ───────────────────────────────────────────


@pytest.fixture(scope="module")
def portrait() -> bytes:
    """The committed portrait's bytes, exactly as they sit in the bucket.

    The file is the same one the smoke test loads, so a fixture that is not a
    decodable single-face image fails there and here for the same reason.
    """
    return ARTIFACT.read_bytes()


@pytest.fixture(scope="module")
def embedding(portrait: bytes) -> np.ndarray:
    """The real engine's vector for that portrait — the value the index is seeded with.

    The engine is the real one, at the same jitter count the child worker runs
    with: the vector the index holds and the vector the worker computes have to
    come from one pipeline, or the distance between them would measure the
    difference between two pipelines instead of the match.
    """
    bgr = cv2.imdecode(np.frombuffer(portrait, dtype=np.uint8), cv2.IMREAD_COLOR)
    assert bgr is not None and bgr.size, f"{ARTIFACT} is not a decodable image"
    engine = InferenceEngine(num_jitters=_JITTERS)
    engine.initialize()
    faces = engine.detect(cv2.cvtColor(bgr, cv2.COLOR_BGR2RGB))
    assert len(faces) == 1, f"expected one face in {ARTIFACT.name}, found {len(faces)}"
    return faces[0].embedding


@pytest.fixture(scope="module", autouse=True)
def migrated() -> None:
    """Bring the schema to head, without dropping what is already there.

    The other integration modules rebuild the schema from scratch because their
    subject *is* the migration. This one's is the pipeline, and a concurrent run
    of the suite is the one thing the task's operating rules forbid disturbing —
    so the upgrade is the idempotent one and every row written here is keyed by a
    fresh uuid rather than by an emptied table.
    """
    alembic_config = AlembicConfig(str(SERVICE_ROOT / "alembic.ini"))
    alembic_config.set_main_option("script_location", str(SERVICE_ROOT / "migrations"))
    command.upgrade(alembic_config, "head")


@pytest.fixture
async def session() -> AsyncIterator[AsyncSession]:
    """A session on the live schema, closed when the test ends."""
    engine = create_engine(str(config.postgres_dsn))
    try:
        async with create_session_factory(engine)() as session:
            yield session
    finally:
        await engine.dispose()


@pytest.fixture
async def aws() -> AsyncIterator[Clients]:
    """Both LocalStack clients, made and closed inside the test's own event loop."""
    aws_session = aiobotocore.session.get_session()
    async with (
        aws_session.create_client("sqs", **_AWS_KWARGS) as sqs,
        aws_session.create_client("s3", **_AWS_KWARGS) as s3,
    ):
        yield Clients(sqs=sqs, s3=s3)


@pytest.fixture
async def queues(aws: Clients) -> AsyncIterator[Queues]:
    """A jobs queue and a results queue, created for this test alone and deleted after.

    Unique names and a teardown delete, because the LocalStack volume outlives a
    run: a queue left behind with a different visibility timeout would make this
    suite depend on what a previous one configured.
    """
    name = f"worker-e2e-{uuid4().hex[:12]}"
    jobs = await _create_queue(
        aws.sqs, name, attributes={"VisibilityTimeout": str(_VISIBILITY_SECONDS)}
    )
    results = await _create_queue(aws.sqs, f"{name}-results")

    yield Queues(jobs=jobs, results=results)

    for url in (jobs, results):
        await aws.sqs.delete_queue(QueueUrl=url)


# ── The worker process ────────────────────────────────────────────────────────


@dataclass
class Worker:
    """A ``python worker.py`` this test started, and the log it wrote."""

    process: asyncio.subprocess.Process
    log_path: Path

    def signal(self, number: int = signal.SIGTERM) -> None:
        """Ask the process to stop, the way a supervisor does."""
        self.process.send_signal(number)

    async def wait(self, *, timeout: float = _WORKER_TIMEOUT) -> int:
        """The process's exit code, or a failure naming what it logged instead.

        A negative code means the process died on a signal and a code the
        entrypoint never returns means it crashed: both are distinguished from
        the non-zero exit a refusal is, by the caller's assertion.
        """
        try:
            return await asyncio.wait_for(self.process.wait(), timeout)
        except TimeoutError:
            pytest.fail(f"the worker did not exit within {timeout:.0f}s\n{self.log()}")

    def log(self) -> str:
        """Everything the process wrote, stderr included, oldest first."""
        text = self.log_path.read_text(encoding="utf-8", errors="replace")
        return text[-4000:]


@asynccontextmanager
async def _worker_process(
    queues: Queues, tmp_path: Path, *, env_overrides: dict[str, str] | None = None
) -> AsyncIterator[Worker]:
    """``python worker.py`` in the service directory, configured by its environment.

    The log goes to a file rather than a pipe: nothing drains a pipe here, and a
    child that wrote more than the buffer holds would block instead of exiting.
    Teardown is unconditional — a failing test must not leave a worker polling a
    queue behind it.
    """
    log_path = tmp_path / "worker.log"
    handle = log_path.open("wb")

    process = await asyncio.create_subprocess_exec(
        sys.executable,
        "worker.py",
        cwd=SERVICE_ROOT,
        env=_worker_env(queues, env_overrides),
        stdout=handle,
        stderr=asyncio.subprocess.STDOUT,
    )
    worker = Worker(process=process, log_path=log_path)
    try:
        yield worker
    finally:
        if process.returncode is None:
            process.send_signal(signal.SIGTERM)
            try:
                await asyncio.wait_for(process.wait(), timeout=15.0)
            except TimeoutError:
                process.kill()
                await process.wait()
        handle.close()


def _worker_env(queues: Queues, overrides: dict[str, str] | None) -> dict[str, str]:
    """The child's environment: this test's queues, and LocalStack for storage.

    Built from the process's own environment so the settings ``tests/conftest.py``
    pinned — the DSN, the match tolerance, the model identity — are the ones the
    child runs with, and then overridden where this test owns the value. Object
    storage is the one that has to be redirected: the suite's ``B2_*`` values are
    Backblaze-shaped on purpose, and the child reads them through the singleton
    ``s3/storage.py`` imports.
    """
    env = {
        **os.environ,
        "SQS_JOB_QUEUE_URL": queues.jobs,
        "SQS_RESULTS_QUEUE_URL": queues.results,
        "SQS_ENDPOINT_URL": _ENDPOINT,
        "SQS_REGION": "us-east-1",
        # A short poll: this suite has nothing to gain from a 20-second long
        # poll, and a stop request is only noticed between polls.
        "SQS_WAIT_TIME_SECONDS": "1",
        "SQS_VISIBILITY_TIMEOUT_SECONDS": str(_VISIBILITY_SECONDS),
        # SQS credentials come from botocore's standard chain — the configuration
        # carries an endpoint and a region and no key pair — so they are supplied
        # here as the sentinels LocalStack accepts.
        "AWS_ACCESS_KEY_ID": "test",
        "AWS_SECRET_ACCESS_KEY": "test",
        "AWS_DEFAULT_REGION": "us-east-1",
        # Object storage, pointed at LocalStack's S3.
        "B2_ENDPOINT_URL": _ENDPOINT,
        "B2_REGION": "us-east-1",
        "B2_ACCESS_KEY_ID": "test",
        "B2_SECRET_ACCESS_KEY": "test",
        "S3_ALLOWED_BUCKETS": json.dumps([_BUCKET]),
        "NUM_JITTERS": str(_JITTERS),
        "LOG_LEVEL": "INFO",
        "PYTHONUNBUFFERED": "1",
    }
    env.update(overrides or {})
    return env


# ── The queue, the bucket and the ledger ──────────────────────────────────────


async def _create_queue(sqs: Any, name: str, *, attributes: dict[str, str] | None = None) -> str:
    return (await sqs.create_queue(QueueName=name, Attributes=attributes or {}))["QueueUrl"]


async def _depth(sqs: Any, queue: str) -> tuple[int, int]:
    """``(visible, invisible)`` — waiting, or received and unacknowledged.

    The two counts together are how a message's state is read from outside: a
    message that has been received and not deleted is invisible, and one that has
    been deleted is in neither count.
    """
    response = await sqs.get_queue_attributes(
        QueueUrl=queue,
        AttributeNames=[
            "ApproximateNumberOfMessages",
            "ApproximateNumberOfMessagesNotVisible",
        ],
    )
    attributes = response["Attributes"]
    return (
        int(attributes["ApproximateNumberOfMessages"]),
        int(attributes["ApproximateNumberOfMessagesNotVisible"]),
    )


async def _drain(sqs: Any, queue: str) -> list[dict[str, Any]]:
    """Everything currently visible on ``queue``, read and taken off it."""
    response = await sqs.receive_message(QueueUrl=queue, MaxNumberOfMessages=10, WaitTimeSeconds=0)
    return response.get("Messages", [])


async def _await_in_flight(sqs: Any, queue: str, *, timeout: float = _QUEUE_TIMEOUT) -> None:
    """Wait until the worker has taken the message and has not acknowledged it.

    Polling the queue's own counts rather than sleeping for a guessed interval:
    the child's first poll happens after it has loaded the model, and the only
    thing that can say when that was is the queue.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        visible, invisible = await _depth(sqs, queue)
        if invisible >= 1:
            assert visible == 0, f"the job is both waiting and in flight: {(visible, invisible)}"
            return
        await asyncio.sleep(0.02)
    pytest.fail(f"the worker did not take the job within {timeout:.0f}s")


async def _await_result(sqs: Any, queue: str, *, timeout: float = _QUEUE_TIMEOUT) -> Any | None:
    """The next result to appear on ``queue``, or ``None`` if none does.

    Polling rather than a single receive: the worker it is waiting for takes
    seconds to start it and seconds to run it.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        delivered = await _drain(sqs, queue)
        if delivered:
            return delivered[0]
        await asyncio.sleep(0.25)
    return None


async def _upload(s3: Any, key: str, body: bytes) -> None:
    """``body`` at ``key`` in the bucket the job message names, creating the bucket."""
    try:
        await s3.create_bucket(Bucket=_BUCKET)
    except ClientError as exc:
        code = exc.response.get("Error", {}).get("Code")
        if code not in {"BucketAlreadyOwnedByYou", "BucketAlreadyExists"}:
            raise
    await s3.put_object(Bucket=_BUCKET, Key=key, Body=body)


async def _send(sqs: Any, queue: str, job: JobMessage) -> str:
    """Put ``job`` on ``queue`` as the producer would, returning the message id."""
    response = await sqs.send_message(QueueUrl=queue, MessageBody=job.model_dump_json())
    return response["MessageId"]


def _job() -> JobMessage:
    """A fresh, well-formed job message naming a key no other test uses."""
    event_id = str(uuid4())
    photo_id = str(uuid4())
    return JobMessage(
        schema_version=SCHEMA_VERSION,
        job_key=f"evt:{event_id}/photo:{photo_id}",
        event_id=event_id,
        photo_id=photo_id,
        bucket=_BUCKET,
        object_key=f"events/{event_id}/{photo_id}.jpg",
        enqueued_at=int(time.time()),
    )


async def _job_row(session: AsyncSession, job_key: str) -> ProcessedJob | None:
    return await session.scalar(select(ProcessedJob).where(ProcessedJob.job_key == job_key))


# ── The two rows a test owns, and hands back ──────────────────────────────────


@pytest.fixture
async def registered(session: AsyncSession, embedding: np.ndarray) -> AsyncIterator[UUID]:
    """A user registered with the portrait's vector, and removed when the test ends.

    The row is written under the configured model identity and deleted afterwards,
    by primary key, so the run leaves the index as it found it. That is not
    tidiness: ``nearest_users`` answers with the ``k`` closest rows of that
    identity and only then applies the distance cap, so registrations left behind
    by earlier runs crowd the current one out of its own query. Measured, not
    assumed — five accumulated rows of the same portrait pushed the sixth out of
    ``k=5`` and a run that should have matched its own user matched nobody.

    The identity written is the child's own — ``_CHILD_SETTINGS`` carries the
    jitter count the worker is started with — so the row and the query are one
    pipeline by construction rather than by two settings happening to agree.
    """
    user_id = uuid4()
    await upsert_embedding(
        session,
        user_id,
        embedding,
        model_name=_CHILD_SETTINGS.face_model_name,
        model_version=_CHILD_SETTINGS.face_model_version,
        preprocessing_version=_CHILD_SETTINGS.recorded_preprocessing_version,
    )
    yield user_id

    await session.execute(delete(UserFaceEmbedding).where(UserFaceEmbedding.user_id == user_id))
    await session.commit()


@pytest.fixture
async def job(session: AsyncSession, aws: Clients) -> AsyncIterator[JobMessage]:
    """A fresh job message for one test, and its traces removed afterwards.

    Every id is new, so nothing this test writes can collide with a row another
    suite owns — and what it does write is handed back: the ledger row the worker
    creates for this job, and the object the test puts in the bucket under this
    message's key. Left behind, both accumulate run after run; the ledger is the
    one that bites first, because ``nearest_users`` returns the ``k`` closest
    rows and rows of the same portrait crowd a later run out of its own query.
    """
    message = _job()
    yield message

    await session.execute(delete(ProcessedJob).where(ProcessedJob.job_key == message.job_key))
    await session.commit()
    await aws.s3.delete_object(Bucket=_BUCKET, Key=message.object_key)


# ── The end-to-end path ───────────────────────────────────────────────────────


async def test_the_worker_takes_one_real_photo_to_the_results_queue(
    aws: Clients,
    queues: Queues,
    session: AsyncSession,
    registered: UUID,
    job: JobMessage,
    portrait: bytes,
    tmp_path: Path,
) -> None:
    """The whole plan in one run: bucket, model, index, queue, ledger.

    The photo goes into LocalStack's S3 under the key the message names, the
    registered user's vector is the real engine's output for that same photo, and
    the child process is the real entrypoint. What comes back is read the way
    Events reads it — through ``schemas.messages`` — and what the ledger holds is
    read back out of PostgreSQL.
    """
    await _upload(aws.s3, job.object_key, portrait)
    await _send(aws.sqs, queues.jobs, job)

    async with _worker_process(queues, tmp_path) as worker:
        delivered = await _await_result(aws.sqs, queues.results)
        assert delivered is not None, f"no result reached the results queue\n{worker.log()}"
        # The result is on the queue; the worker is stopped the way a supervisor
        # stops it, and the batch in hand — the delete that follows the publish —
        # has to complete before the process leaves.
        worker.signal()
        assert await worker.wait() == 0, worker.log()

    result = parse_result_message(delivered["Body"])
    assert result.schema_version == SCHEMA_VERSION
    assert result.status == "completed"
    assert result.error is None
    assert (result.job_key, result.event_id, result.photo_id) == (
        job.job_key,
        job.event_id,
        job.photo_id,
    )
    assert result.faces_detected == 1

    matched = next((match for match in result.matches if match.user_id == registered), None)
    assert matched is not None, f"the seeded user is not in {result.matches}"
    # The stored vector and the photo's vector are the same face under the same
    # pipeline, so this is a near-exact hit rather than a threshold coincidence:
    # a result that merely passed `max_distance` would not say the index was
    # queried with the right vector.
    assert matched.distance < 0.05, f"the match is too far to be the same face: {matched.distance}"

    row = await _job_row(session, job.job_key)
    assert row is not None, "the ledger has no row for a job that produced a result"
    assert row.status is JobStatus.COMPLETED
    assert row.result_id == delivered["MessageId"]

    # Acknowledged, and only after the result was published: the message is in
    # neither of the queue's counts.
    assert await _depth(aws.sqs, queues.jobs) == (0, 0)
    assert await _drain(aws.sqs, queues.jobs) == []

    assert "worker ready" in worker.log(), worker.log()


async def test_a_result_that_never_left_is_never_acknowledged(
    aws: Clients,
    queues: Queues,
    session: AsyncSession,
    job: JobMessage,
    portrait: bytes,
    tmp_path: Path,
) -> None:
    """A job whose result could not be sent is left on the queue, not deleted.

    The child is pointed at a results queue that does not exist, so its publish is
    refused — LocalStack answers ``QueueDoesNotExist``, which the consumer
    classifies as transient — and everything that follows is the discipline this
    whole path exists for: no result was sent, so nothing is marked finished, and
    the job's message is still on the job queue, invisible and undeleted, which is
    the state SQS redelivers from. The ledger holds no terminal row for it.

    **Why this test rather than one that watches the delete follow the publish.**
    That ordering cannot be observed from outside the worker: the two calls are
    milliseconds apart and what remains afterwards is the same either way — a
    result on the queue and no message, which the happy-path test already pins.
    A violation is only visible while a job has a result that never arrived, so
    this test arranges exactly that, deterministically, rather than sampling a
    queue at a frequency that would usually miss the window. Measured: mutating
    the consumer to delete before it publishes leaves this module green *except*
    here, and is caught by
    ``test_the_message_is_deleted_only_after_the_result_is_published``.
    """
    missing_results = f"{_ENDPOINT}/000000000000/gone-{uuid4().hex[:12]}"
    await _upload(aws.s3, job.object_key, portrait)
    await _send(aws.sqs, queues.jobs, job)

    async with _worker_process(
        queues, tmp_path, env_overrides={"SQS_RESULTS_QUEUE_URL": missing_results}
    ) as worker:
        await _await_in_flight(aws.sqs, queues.jobs)
        # Long enough for the pipeline to have run and its publish to have been
        # refused; the state asserted next is one a correct worker holds for as
        # long as the delivery lasts, so this is a floor and not a deadline.
        await asyncio.sleep(_PIPELINE_SECONDS)

        assert await _depth(aws.sqs, queues.jobs) == (0, 1), worker.log()
        worker.signal()
        assert await worker.wait() == 0, worker.log()

    # Still there after a clean stop: a shutdown does not acknowledge it either.
    assert await _depth(aws.sqs, queues.jobs) == (0, 1), worker.log()
    assert await _drain(aws.sqs, queues.results) == []

    row = await _job_row(session, job.job_key)
    assert row is None or row.status is JobStatus.PROCESSING, (
        f"a job whose result never left is recorded as finished: {row.status}\n{worker.log()}"
    )


async def test_a_signal_mid_flight_leaves_the_job_unacknowledged_and_finishes_it(
    aws: Clients,
    queues: Queues,
    session: AsyncSession,
    registered: UUID,
    job: JobMessage,
    portrait: bytes,
    tmp_path: Path,
) -> None:
    """A shutdown that lands mid-flight: nothing acknowledged, the batch finished.

    Two halves, and the ordering between them is the point. At the moment the
    signal is delivered the job's message is still on the queue — received and
    invisible, which is what "not acknowledged" looks like from outside — and
    nothing has been published for it. Then the batch in hand runs to completion:
    the result is published, the ledger row is written, and the delete follows
    the publish. A worker that acknowledged a job it had not processed, or that
    dropped one mid-flight, fails one of the two halves.
    """
    await _upload(aws.s3, job.object_key, portrait)
    await _send(aws.sqs, queues.jobs, job)

    async with _worker_process(queues, tmp_path) as worker:
        await _await_in_flight(aws.sqs, queues.jobs)

        # Mid-flight: the message has been taken and not deleted, and no result
        # exists for it. This is the state the shutdown arrives into.
        assert await _depth(aws.sqs, queues.jobs) == (0, 1)
        assert await _drain(aws.sqs, queues.results) == []

        worker.signal(signal.SIGTERM)
        assert await worker.wait() == 0, worker.log()

    delivered = await _await_result(aws.sqs, queues.results)
    assert delivered is not None, (
        f"a job that was in flight when the signal arrived published nothing\n{worker.log()}"
    )
    result = parse_result_message(delivered["Body"])
    assert result.status == "completed"
    assert any(match.user_id == registered for match in result.matches), result.matches

    row = await _job_row(session, job.job_key)
    assert row is not None
    assert row.status is JobStatus.COMPLETED

    # Deleted, but only once the job had been run and its result published.
    assert await _depth(aws.sqs, queues.jobs) == (0, 0)
    assert await _drain(aws.sqs, queues.jobs) == []


async def test_the_worker_refuses_an_object_past_the_configured_image_size(
    aws: Clients,
    queues: Queues,
    session: AsyncSession,
    job: JobMessage,
    tmp_path: Path,
) -> None:
    """``MAX_IMAGE_SIZE_MB`` bounds this process's fetch, as it bounds the API's upload.

    One setting, two processes that read image bytes, and each has its own seam
    for it: the upload stops reading one byte past the limit and the storage
    adapter refuses an object whose declared size is past its own. When only the
    upload was wired to the setting, the adapter's own default decided — so an
    operator who raised the limit got the API accepting a photo this worker then
    refused *permanently*: an over-large object is a terminal failure, so the
    message is deleted and the photo is dropped.

    The failure's code is what separates the two halves of the wiring. The object
    here is over the limit the worker is started with and is not an image at all,
    so a worker that fetched it would fail the job as undecodable
    (``invalid_image``); the cap refuses it as ``object_too_large`` before a byte
    of it is read.
    """
    await _upload(aws.s3, job.object_key, b"\x00" * (2 * 1024 * 1024))
    await _send(aws.sqs, queues.jobs, job)

    async with _worker_process(
        queues, tmp_path, env_overrides={"MAX_IMAGE_SIZE_MB": "1"}
    ) as worker:
        delivered = await _await_result(aws.sqs, queues.results)

    assert delivered is not None, f"the refusal never reached the results queue\n{worker.log()}"
    result = parse_result_message(delivered["Body"])
    assert result.status == "failed"
    assert result.error == "object_too_large", result.error

    row = await _job_row(session, job.job_key)
    assert row is not None
    assert row.status is JobStatus.FAILED


async def test_a_model_that_will_not_load_exits_non_zero_without_taking_the_job(
    aws: Clients,
    queues: Queues,
    session: AsyncSession,
    job: JobMessage,
    portrait: bytes,
    tmp_path: Path,
) -> None:
    """A worker whose model will not load refuses to start, and takes nothing with it.

    The model is made to fail the way a broken install fails: a ``face_recognition``
    module that raises on import, first on the child's path, so the failure comes
    out of ``InferenceEngine.initialize()`` exactly as a missing or corrupt dlib
    model would. A valid job is waiting on the queue the whole time.

    The exit code is asserted exactly, because a crash is also "non-zero": ``1``
    is the entrypoint's own refusal, and a process killed by a signal reports a
    negative code instead. The receive count is the other half — the message is
    still visible, and its first delivery is this test's, so the worker never
    took it.
    """
    stub = tmp_path / "face_recognition.py"
    stub.write_text('raise ImportError("the model weights are not in this install")\n')

    await _upload(aws.s3, job.object_key, portrait)
    await _send(aws.sqs, queues.jobs, job)

    async with _worker_process(queues, tmp_path, env_overrides={"PYTHONPATH": str(tmp_path)}) as w:
        exit_code = await w.wait()
        log = w.log()

    assert exit_code == 1, f"the worker exited {exit_code} instead of refusing\n{log}"
    assert "the face model did not load" in log, log
    assert "worker ready" not in log, "a worker that never loaded the model must not report ready"

    # Untouched: still waiting on the queue, and the delivery this test reads it
    # with is its first — SQS's own counter, so a worker that had taken the
    # message before refusing to start would read 2 here.
    assert await _depth(aws.sqs, queues.jobs) == (1, 0)
    received = await aws.sqs.receive_message(
        QueueUrl=queues.jobs,
        MaxNumberOfMessages=10,
        WaitTimeSeconds=0,
        AttributeNames=["ApproximateReceiveCount"],
    )
    messages = received.get("Messages", [])
    assert len(messages) == 1
    assert messages[0]["Attributes"]["ApproximateReceiveCount"] == "1"

    assert await _drain(aws.sqs, queues.results) == []
    assert await _job_row(session, job.job_key) is None
