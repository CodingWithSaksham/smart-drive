"""Unit tests for the queue consumer in ``indexer/sqs``.

Three boundaries are doubled here, and each stands for a different question.
The **SQS client** is a fake that records every call, so the tests can read the
order of operations — the whole point of the module is that a message is deleted
only once its result is on the queue. The **ledger** is an in-memory
``processed_jobs`` with the same rules as the SQL, so idempotency and staleness
are exercised as behaviour rather than asserted as a call. The **pipeline**
(storage, detection, matching) is stubbed, because nothing here is about dlib or
B2: what is under test is what the consumer decides about a message that
succeeded, failed permanently, failed transiently, was never parseable, or had
already been done.

The failures are the subject of most of these tests, and the polarity of each one
is the difference between a photo that is retried and a photo that is silently
dropped. Both directions are asserted: a permanent failure publishes a terminal
result and is then acknowledged, a transient one does neither — and the two
failures that carry no ``code`` of their own (R50) are pinned on both sides.

The result bodies are asserted through the contract's own parser: what leaves the
consumer has to be a message Events can read.

**The job queue's second type is the section at the end of this file.** A scan
request names a user rather than a photo, so it has no ``job_key`` and the ledger
must never see it; what it needs instead is three more boundaries doubled — the
registration read, the scan and the presences the scan's rows become. The
presences are *not* stubbed: they go out through the same fake queue client the
results do, and are read back through the contract, because that is the claim
worth pinning — the worker puts messages on the queue that Events can read.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import logging
import threading
import time
from dataclasses import dataclass, field
from typing import TYPE_CHECKING, Any
from unittest.mock import AsyncMock
from uuid import UUID

import numpy as np
import pytest
from botocore.exceptions import BotoCoreError, ClientError
from sqlalchemy import String
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.ext.asyncio import AsyncSession

import observability
from config import Config
from database.models import JOB_KEY_MAX_CHARS, JobStatus, ProcessedJob, UserFaceEmbedding
from database.repositories import IncompatibleVectorError
from indexer import sqs as indexer_sqs
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceError
from indexer.pipeline import DecoderOutOfMemoryError, InvalidImageError
from indexer.sqs import JobConsumer
from s3.storage import AccessDenied, ObjectNotFound, TransientStorageError
from schemas.messages import (
    SCHEMA_VERSION,
    ContractError,
    JobMessage,
    Match,
    PresenceMessage,
    ScanRequestMessage,
    parse_results_queue_message,
)

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Callable

pytestmark = pytest.mark.unit

# ── The job fixture ───────────────────────────────────────────────────────────

_EVENT_ID = "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
_PHOTO_ID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"
_JOB_KEY = f"evt:{_EVENT_ID}/photo:{_PHOTO_ID}"
_BUCKET = "smartdrive-event-photos"


def _job(**overrides: Any) -> JobMessage:
    """A valid job message; the tests that vary a field name it."""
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
    return JobMessage(**values)


def _body(**overrides: Any) -> str:
    """The body a producer would put on the queue for :func:`_job`."""
    return _job(**overrides).model_dump_json()


def _message(
    body: str | None = None, *, receipt: str = "rh-1", receive_count: int = 1
) -> dict[str, Any]:
    """One SQS message as ``receive_message`` hands it over."""
    message: dict[str, Any] = {
        "MessageId": f"sender-{receipt}",
        "ReceiptHandle": receipt,
        "Attributes": {"ApproximateReceiveCount": str(receive_count)},
    }
    if body is not None:
        message["Body"] = body
    return message


_SCAN_USER = UUID("a1e6d4c2-7f38-4b90-8d21-5c9e0f7b6a43")

# The two photographs the scan's stub answers with: one the user appears in, and
# one they do not, so an assertion can tell a publish per row from a publish per
# scan. Both are an event and a photo the job fixture above does not use.
_SCAN_EVENT = "3c7d9e10-2b45-4f68-9a01-6d3e8f2b7c54"
_SCAN_PHOTO = "f4b8a0d6-1e59-4c72-8b3f-9d0a6e2c5f71"


def _scan_body(**overrides: Any) -> str:
    """The body the API puts on the job queue when a user registers.

    Built through the contract rather than written as JSON, so a test that varies
    a field varies the message the API will really enqueue — the dispatcher is
    what reads it, and a hand-written body could disagree with the model the
    producer uses without anything noticing.
    """
    values: dict[str, Any] = {
        "message_type": "scan_request",
        "schema_version": SCHEMA_VERSION,
        "user_id": _SCAN_USER,
        "requested_at": 1730000000,
    }
    values.update(overrides)
    return ScanRequestMessage(**values).model_dump_json()


def _redrive_policy(max_receive_count: int) -> str:
    """A RedrivePolicy as the queue's own attribute holds it: max count as a string."""
    return json.dumps(
        {
            "deadLetterTargetArn": "arn:aws:sqs:us-east-1:000000000000:jobs-dlq",
            "maxReceiveCount": str(max_receive_count),
        }
    )


_USER = UUID("3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90")


def _face() -> DetectedFace:
    return DetectedFace(
        embedding=np.zeros(EMBEDDING_DIM, dtype=np.float32),
    )


def _fail_at(
    seam: str, storage: StubStorage, detector: StubDetector, matcher: StubMatcher, failure: Any
) -> None:
    """Make the named stage raise ``failure`` — the pipeline's three halves."""
    {"storage": storage, "detector": detector, "matcher": matcher}[seam].failure = failure


# ── Doubles ───────────────────────────────────────────────────────────────────


class _Clock:
    """A monotonic clock the test moves by hand, standing in for ``indexer.sqs``'s.

    The consumer reads ``time.monotonic`` through the stdlib module it imported,
    so replacing that name *inside the module* leaves asyncio's own reference —
    and the loop's timers — untouched. Anything the module asks of it that this
    does not answer is forwarded to the real module.
    """

    def __init__(self, now: float = 1_000.0) -> None:
        self.now = now

    def monotonic(self) -> float:
        return self.now

    def time(self) -> float:
        return self.now

    def __getattr__(self, name: str) -> Any:
        return getattr(time, name)


@pytest.fixture
def clock(monkeypatch: pytest.MonkeyPatch) -> _Clock:
    """The consumer's clock, moved by hand — see :class:`_Clock`."""
    clock = _Clock()
    monkeypatch.setattr(indexer_sqs, "time", clock)
    return clock


def _gap_before_the_claim(monkeypatch: pytest.MonkeyPatch, clock: _Clock, seconds: float) -> None:
    """Make the time between this delivery's receive and its claim ``seconds``.

    ``parse_job_queue_message`` is one of the steps that really sits in that gap —
    the others are opening a session and waiting for a concurrency slot — so moving
    the clock there models the gap without adding a seam to the module for it.
    """
    real_parse = indexer_sqs.parse_job_queue_message

    def slow_parse(body: Any) -> Any:
        clock.now += seconds
        return real_parse(body)

    monkeypatch.setattr(indexer_sqs, "parse_job_queue_message", slow_parse)


class FakeSqsClient:
    """The SQS seam: scripted receipts and a log of every call it was given.

    ``calls`` is the ordered log — ``receive``, ``send``, ``send_batch``,
    ``delete``, ``attributes`` — because the consumer's central rule is about the
    *order* of two of them. ``sent`` keeps the bodies, whether they went one at a
    time or in a batch, and the message id it answers with is derived from the
    body, so a test can tell which result a row recorded. ``sent_batches`` keeps
    the batch as it was handed over, which is the only place a test can see how
    many messages one call carried.

    ``refused_batch`` is the queue's per-entry refusal: the N-th batch call comes
    back with a ``Failed`` list naming its last entry instead of a delivered one.
    That is the shape worth being able to reach, because ``SendMessageBatch``
    reports it rather than refusing the call, and a test has to be able to show
    what the consumer does with a batch that landed in part.
    """

    def __init__(self) -> None:
        self.received: list[dict[str, Any]] = []
        self.batches: list[list[dict[str, Any]]] = []
        self.sent: list[tuple[str, str]] = []
        self.sent_batches: list[list[str]] = []
        self.deleted: list[str] = []
        self.calls: list[str] = []
        self.attributes_asked = 0
        self.redrive_policy: str | None = None
        self.send_failure: BaseException | None = None
        self.refused_batch: int | None = None
        self._next_message_id = 0

    def script(self, *batches: list[dict[str, Any]]) -> None:
        """The batches the next receives answer with, in order."""
        self.batches.extend(batches)

    async def receive_message(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append("receive")
        self.received.append(kwargs)
        # A real receive is a network round trip and always suspends; without
        # this the poll loop would run a coroutine that never yields and no
        # timer — a test's `wait_for`, or a shutdown's `stop` — could fire.
        await asyncio.sleep(0)
        if not self.batches:
            return {}
        return {"Messages": self.batches.pop(0)}

    async def send_message(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append("send")
        if self.send_failure is not None:
            raise self.send_failure
        self._delivered(str(kwargs["MessageBody"]))
        return {"MessageId": self.sent[-1][0]}

    async def send_message_batch(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append("send_batch")
        entries = list(kwargs["Entries"])
        self.sent_batches.append([str(entry["MessageBody"]) for entry in entries])
        if self.refused_batch == len(self.sent_batches):
            # Everything but the last entry was taken, which is what a partial
            # batch looks like from the caller's side: a successful call whose
            # ``Failed`` list names what did not land.
            landed, refused = entries[:-1], entries[-1]
            for entry in landed:
                self._delivered(str(entry["MessageBody"]))
            return {"Failed": [{"Id": str(refused["Id"]), "Code": "InternalError"}]}
        for entry in entries:
            self._delivered(str(entry["MessageBody"]))
        return {}

    def _delivered(self, body: str) -> None:
        """One body that reached the queue: kept, with the id a send would answer with."""
        self._next_message_id += 1
        message_id = f"msg-{json.loads(body)['photo_id']}-{self._next_message_id}"
        self.sent.append((message_id, body))

    async def delete_message(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append("delete")
        self.deleted.append(str(kwargs["ReceiptHandle"]))
        return {}

    async def get_queue_attributes(self, **kwargs: Any) -> dict[str, Any]:
        self.calls.append("attributes")
        self.attributes_asked += 1
        if self.redrive_policy is None:
            return {"Attributes": {}}
        return {"Attributes": {"RedrivePolicy": self.redrive_policy}}


@dataclass
class LedgerRow:
    """One ``processed_jobs`` row, as the fake ledger holds it."""

    status: JobStatus = JobStatus.PROCESSING
    event_id: str = _EVENT_ID
    photo_id: str = _PHOTO_ID
    received_at: float = field(default_factory=time.monotonic)
    result_id: str | None = None


class FakeLedger:
    """``processed_jobs`` in memory, with the rules the SQL applies.

    The rules, not the calls: a claim succeeds when the key is unknown or when
    the row has been ``processing`` for longer than the window it is handed, and
    a terminal row is never re-claimed. What the SQL does with the same rules is
    the integration suite's subject.

    ``clock`` is the ledger's own notion of now — ``time.monotonic`` unless a test
    hands it a hand-moved one, which the tests about the window's anchor do: they
    are about where a window is measured from, and real microseconds are the
    difference between the two answers.
    """

    def __init__(self, log: list[str]) -> None:
        self.rows: dict[str, LedgerRow] = {}
        self.claims: list[tuple[str, str, str, float]] = []
        self.completed: list[tuple[str, str | None]] = []
        self.failed: list[tuple[str, str | None]] = []
        self.clock: Callable[[], float] = time.monotonic
        self._log = log

    def seed(
        self,
        job_key: str,
        status: JobStatus,
        *,
        age_seconds: float = 0.0,
        event_id: str = _EVENT_ID,
        photo_id: str = _PHOTO_ID,
    ) -> None:
        """A row that already exists when the message arrives.

        The identities default to the fixture job's; the pair is what tells a
        duplicate delivery from a key reused for another photo, so a test about
        the second names its own.
        """
        self.rows[job_key] = LedgerRow(
            status=status,
            event_id=event_id,
            photo_id=photo_id,
            received_at=self.clock() - age_seconds,
        )

    async def claim_job(
        self,
        session: AsyncSession,
        job_key: str,
        event_id: str,
        photo_id: str,
        *,
        stale_after_seconds: float,
    ) -> bool:
        self._log.append(f"claim:{job_key}")
        self.claims.append((job_key, event_id, photo_id, stale_after_seconds))
        row = self.rows.get(job_key)
        if row is None:
            self.rows[job_key] = LedgerRow(received_at=self.clock())
            return True
        if row.status is not JobStatus.PROCESSING:
            return False
        if self.clock() - row.received_at <= stale_after_seconds:
            return False
        self.rows[job_key] = LedgerRow(received_at=self.clock())
        return True

    async def existing_job(self, session: AsyncSession, job_key: str) -> LedgerRow | None:
        return self.rows.get(job_key)

    async def mark_job_completed(
        self, session: AsyncSession, job_key: str, *, result_id: str | None
    ) -> None:
        self._log.append(f"completed:{job_key}")
        self.completed.append((job_key, result_id))
        self.rows[job_key] = LedgerRow(status=JobStatus.COMPLETED, result_id=result_id)

    async def mark_job_failed(
        self, session: AsyncSession, job_key: str, *, result_id: str | None
    ) -> None:
        self._log.append(f"failed:{job_key}")
        self.failed.append((job_key, result_id))
        self.rows[job_key] = LedgerRow(status=JobStatus.FAILED, result_id=result_id)


class StubStorage:
    """The retrieval seam: the object's bytes, or the failure under test."""

    def __init__(self, log: list[str]) -> None:
        self.references: list[str] = []
        self.image = b"\xff\xd8\xff\xe0the bytes of a photo"
        self.failure: BaseException | None = None
        self.concurrency: ConcurrencyProbe | None = None
        self.delay = 0.0
        self._log = log

    async def download_image(self, storage_reference: str) -> bytes:
        self._log.append(f"download:{storage_reference}")
        self.references.append(storage_reference)
        if self.concurrency is not None:
            self.concurrency.enter()
        try:
            if self.delay:
                await asyncio.sleep(self.delay)
            if self.failure is not None:
                raise self.failure
            return self.image
        finally:
            if self.concurrency is not None:
                self.concurrency.leave()


class ConcurrencyProbe:
    """How many jobs were inside a section at once, and the most that ever were.

    A lock rather than a bare counter because the section is entered from more
    than one coroutine at a time.
    """

    def __init__(self) -> None:
        self._lock = threading.Lock()
        self.active = 0
        self.peak = 0

    def enter(self) -> None:
        with self._lock:
            self.active += 1
            self.peak = max(self.peak, self.active)

    def leave(self) -> None:
        with self._lock:
            self.active -= 1


class StubDetector:
    """Stands in for ``detect_faces``.

    Synchronous on purpose: the real stage is a blocking dlib call, and the
    consumer's job is to push it off the event loop — a coroutine stub could not
    show whether that happened.
    """

    def __init__(self, *, faces: list[DetectedFace] | None = None) -> None:
        self.faces = [_face()] if faces is None else faces
        self.delay = 0.0
        self.failure: BaseException | None = None
        self.calls: list[tuple[bytes, Any, Any]] = []
        self.threads: list[int] = []

    def __call__(self, image_bytes: bytes, *, engine: Any, settings: Any) -> list[DetectedFace]:
        self.calls.append((image_bytes, engine, settings))
        self.threads.append(threading.get_ident())
        if self.delay:
            time.sleep(self.delay)
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


class StubMatcher:
    """Stands in for ``match_faces``: the matches, or the failure under test."""

    def __init__(self) -> None:
        self.calls: list[tuple[Any, Any]] = []
        self.matches: list[Any] = []
        self.failure: BaseException | None = None

    async def __call__(self, session: AsyncSession, faces: Any, *, settings: Any) -> list[Any]:
        self.calls.append((faces, settings))
        if self.failure is not None:
            raise self.failure
        return list(self.matches)


class StubUsers:
    """``registered_user`` in memory: the rows a test seeds, and who was asked for.

    The value it answers with is the model's own instance, built in memory rather
    than substituted: the consumer reads three columns off it — the embedding and
    the identity triple — and a double that answered a tuple or a stand-in object
    would let a call site read a column the real row does not have.
    """

    def __init__(self, settings: Config) -> None:
        self._settings = settings
        self.rows: dict[UUID, UserFaceEmbedding] = {}
        self.asked: list[UUID] = []

    def seed(
        self,
        user_id: UUID,
        *,
        embedding: list[float] | None = None,
        model_name: str | None = None,
        model_version: str | None = None,
        preprocessing_version: str | None = None,
    ) -> None:
        """The registration the read will find.

        Under the deployed identity unless a test names another part of it, for
        the reason the integration fixture writes with the settings' own triple:
        a scan is only meaningful against a vector from the pipeline that
        produced the faces, so a test that seeds a comparable registration should
        not have to spell the identity out — and the test that seeds an
        incomparable one says exactly which part moved.
        """
        self.rows[user_id] = UserFaceEmbedding(
            user_id=user_id,
            embedding=[0.5] * EMBEDDING_DIM if embedding is None else embedding,
            model_name=self._settings.face_model_name if model_name is None else model_name,
            model_version=(
                self._settings.face_model_version if model_version is None else model_version
            ),
            preprocessing_version=(
                self._settings.recorded_preprocessing_version
                if preprocessing_version is None
                else preprocessing_version
            ),
        )

    async def __call__(self, session: Any, user_id: UUID) -> UserFaceEmbedding | None:
        self.asked.append(user_id)
        return self.rows.get(user_id)


class StubScanner:
    """``scan_faces`` in memory: the photographs a test says the scan found.

    ``calls`` keeps what the consumer handed it — the session, the vector and the
    settings — so a test can pin the vector as the *registration's* rather than
    something the worker invented, and the settings as the deployment's rather
    than a stand-in.
    """

    def __init__(self) -> None:
        self.found: list[tuple[str, str, float]] = []
        self.calls: list[tuple[Any, Any, Config]] = []

    async def __call__(
        self, session: Any, embedding: Any, *, settings: Config
    ) -> list[tuple[str, str, float]]:
        self.calls.append((session, embedding, settings))
        return list(self.found)


class StubSessionFactory:
    """Sessions for the ledger and the matcher — both of which are stubbed too.

    The sessions it hands out are kept, so a test can read what was done to one:
    a database failure leaves the session's transaction aborted, and the rollback
    that clears it is observable only on the object itself.
    """

    def __init__(self) -> None:
        self.opened = 0
        self.entered = 0
        self.handed_out: list[AsyncMock] = []

    def __call__(self) -> Any:
        self.opened += 1
        return self._session()

    @contextlib.asynccontextmanager
    async def _session(self) -> AsyncIterator[AsyncSession]:
        self.entered += 1
        session = AsyncMock(spec=AsyncSession)
        self.handed_out.append(session)
        yield session


def _only_result(client: FakeSqsClient) -> dict[str, Any]:
    """The single result body the client was handed, read through the contract."""
    assert len(client.sent) == 1, f"expected exactly one result, saw {len(client.sent)}"
    return json.loads(parse_results_queue_message(client.sent[0][1]).model_dump_json())


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture
def settings() -> Config:
    """Configuration whose values are all distinct from the code's defaults.

    Every value the consumer reads is set somewhere a literal would not be: a
    module that had hard-coded a batch size, a wait, a visibility timeout, a
    concurrency or a job bound would fail the assertions below rather than pass
    on a default. The bound is nine seconds rather than the default's two
    minutes so that no test here runs under a clock it cannot see; the test that
    watches the bound fire lowers it again, to one.
    """
    return Config(
        sqs_job_queue_url="http://localhost:4566/000000000000/jobs-under-test",
        sqs_results_queue_url="http://localhost:4566/000000000000/results-under-test",
        sqs_max_messages=3,
        sqs_wait_time_seconds=7,
        sqs_visibility_timeout_seconds=11,
        worker_concurrency=2,
        job_timeout_seconds=9,
        match_max_distance=0.6,
        match_neighbours=5,
        s3_allowed_buckets=[_BUCKET],
        jwks_url="http://test/jwks",
    )


@pytest.fixture
def log() -> list[str]:
    """The order the two doubled sides of a job were touched in, together."""
    return []


@pytest.fixture
def client() -> FakeSqsClient:
    return FakeSqsClient()


@pytest.fixture
def ledger(monkeypatch: pytest.MonkeyPatch, log: list[str]) -> FakeLedger:
    """The ledger, installed in place of the repository functions it stands for."""
    stub = FakeLedger(log)
    for name in ("claim_job", "existing_job", "mark_job_completed", "mark_job_failed"):
        monkeypatch.setattr(indexer_sqs, name, getattr(stub, name))
    return stub


@pytest.fixture
def storage(log: list[str]) -> StubStorage:
    return StubStorage(log)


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
def users(monkeypatch: pytest.MonkeyPatch, settings: Config) -> StubUsers:
    """The registration read, installed in place of the repository function."""
    stub = StubUsers(settings)
    monkeypatch.setattr(indexer_sqs, "registered_user", stub)
    return stub


@pytest.fixture
def scanner(monkeypatch: pytest.MonkeyPatch) -> StubScanner:
    """The scan, installed in place of ``indexer.retroactive.scan_faces``."""
    stub = StubScanner()
    monkeypatch.setattr(indexer_sqs, "scan_faces", stub)
    return stub


@pytest.fixture
def sessions() -> StubSessionFactory:
    return StubSessionFactory()


@pytest.fixture
def engine() -> object:
    """The engine the consumer hands to the detection stage — opaque here."""
    return object()


@pytest.fixture
def consumer(
    client: FakeSqsClient,
    settings: Config,
    storage: StubStorage,
    engine: object,
    sessions: StubSessionFactory,
    detector: StubDetector,
    matcher: StubMatcher,
) -> JobConsumer:
    """The consumer under test, wired to the doubles.

    The pipeline stubs are requested here rather than by each test: every test
    in this module is about the consumer's decisions, and a test that forgot to
    ask for one of them would quietly run the real stage over the stub's bytes —
    failing for a reason that has nothing to do with what it asserts.
    """
    return JobConsumer(
        client=client,
        settings=settings,
        storage=storage,
        engine=engine,
        session_factory=sessions,
    )


# ── The polling call ──────────────────────────────────────────────────────────


async def test_the_receive_call_takes_every_number_from_configuration(
    consumer: JobConsumer, client: FakeSqsClient, settings: Config
) -> None:
    """Batch size, long-poll wait and visibility timeout are the deployment's.

    All three are asserted against values that are not the settings' defaults, so
    a literal in the module — 10, 20, 60 — fails here. The queue is the
    configured one too: a consumer that polled the results queue would publish
    into the queue it reads.
    """
    client.script([])

    await consumer.poll_once()

    (received,) = client.received
    assert received["QueueUrl"] == str(settings.sqs_job_queue_url)
    assert received["MaxNumberOfMessages"] == 3
    assert received["WaitTimeSeconds"] == 7
    assert received["VisibilityTimeout"] == 11
    # Without the count the DLQ rule cannot run, so it is the one attribute the
    # receive asks for and the list stays exact: a second one added back here
    # fails, and the queue's own `ApproximateAgeOfOldestMessage` is what an
    # operator watches for lag rather than anything this call could carry.
    assert received["AttributeNames"] == ["ApproximateReceiveCount"]


async def test_the_consumer_polls_until_it_is_stopped(
    consumer: JobConsumer, client: FakeSqsClient
) -> None:
    """``run`` keeps polling — an empty queue does not end it — until ``stop`` is called.

    The loop is what the entrypoint drives, and the flag is how a SIGTERM reaches
    it without cancelling a job that is mid-flight. Both halves are pinned: the
    stop is only requested once several polls have happened, so a loop that
    returned after one would never let it be requested and the test would time
    out; and the count is asserted after the fact.
    """
    client.script([])

    async def stop_after_three_polls() -> None:
        while len(client.received) < 3:
            # A bare yield, so the gathered poller gets a turn: a task that
            # never suspends would hold the loop and no poll would happen.
            await asyncio.sleep(0)
        consumer.stop()

    await asyncio.wait_for(asyncio.gather(consumer.run(), stop_after_three_polls()), timeout=2.0)

    assert len(client.received) >= 3


# ── The acknowledgement order ─────────────────────────────────────────────────


async def test_the_message_is_deleted_only_after_the_result_is_published(
    consumer: JobConsumer, client: FakeSqsClient
) -> None:
    """Publish first, acknowledge second — the order is the whole guarantee.

    A message deleted before its result reached the queue is a photo nobody will
    ever be told about; the reverse — a published result whose delete failed —
    costs one duplicate delivery, which ``processed_jobs`` absorbs.
    """
    client.script([_message(_body())])

    await consumer.poll_once()

    assert client.calls.index("send") < client.calls.index("delete")
    assert client.deleted == ["rh-1"]


async def test_a_failed_delete_costs_a_redelivery_and_not_a_lost_job(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """A delete that raises does not stop the loop and does not undo the result.

    The message comes back, the ledger says the job is done, and the duplicate
    delivery is acknowledged then — which is the window ``processed_jobs`` was
    built for.
    """
    client.script([_message(_body())])

    async def refuse_delete(**kwargs: Any) -> dict[str, Any]:
        raise ClientError(
            {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "DeleteMessage"
        )

    client.delete_message = refuse_delete  # type: ignore[method-assign]

    await consumer.poll_once()

    assert ledger.completed == [(_JOB_KEY, client.sent[0][0])]
    assert client.deleted == []
    assert consumer.counters.retried == 1


async def test_a_publish_failure_leaves_the_message_for_redelivery(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """A result that never reached the queue is not acknowledged.

    The send fails, so nothing is deleted and nothing is recorded as done: the
    job has neither a result nor a row saying it has one, and SQS redelivers it.
    """
    client.script([_message(_body())])
    client.send_failure = ClientError(
        {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "SendMessage"
    )

    await consumer.poll_once()

    assert client.deleted == []
    assert ledger.completed == []
    assert ledger.failed == []
    assert consumer.counters.published == 0
    assert consumer.counters.retried == 1


async def test_a_result_too_large_for_the_queue_is_never_retried_for_its_own_sake(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """A body SQS can never accept is permanent, and it cannot be announced either.

    The correlation strings are echoed into the result and the contract bounds
    none of them, so an ``event_id`` near SQS's 256 KiB cap produces a body past
    it. The key is no longer a lever a producer can pull — the ledger bounds it,
    and a job whose key is past that bound is refused before the pipeline runs —
    which is why this lever is the ``event_id``. The send is refused before it
    leaves — retrying cannot shrink the body — and the terminal result that would
    report the failure carries the same oversized strings, so this job's outcome
    cannot go to Events at all: the message is left for redrive to land in the
    DLQ, where a person can see it.
    """
    client.script([_message(_body(event_id="e" * 262_000))])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert ledger.failed == []
    assert consumer.counters.refused == 1
    assert consumer.counters.published == 0


# ── Which queue a failure came from ───────────────────────────────────────────


def test_a_queue_failure_is_named_for_the_queue_the_call_was_against() -> None:
    """Two queues, two codes — and the polarity is the same on both.

    The classifier is shared by every queue call this module makes, and only one
    of them is the results queue: the acknowledgement and the redrive-policy read
    are calls against the *job* queue. Naming those ``results_queue_error`` paged
    whoever alarms on the results queue for a job-queue failure, and put a queue
    in the log that the failure never involved. Which queue a call was against
    says nothing about whether a retry could help, so both stay transient — and
    the queue branch is the only thing that changes: everything else still
    classifies as it does everywhere else.
    """
    refused = ClientError(
        {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "DeleteMessage"
    )
    unreachable = BotoCoreError()

    assert indexer_sqs.classify_job_queue_failure(refused) == indexer_sqs.Failure(
        "job_queue_error", permanent=False
    )
    assert indexer_sqs.classify_job_queue_failure(unreachable) == indexer_sqs.Failure(
        "job_queue_error", permanent=False
    )
    assert indexer_sqs.classify_failure(refused) == indexer_sqs.Failure(
        "results_queue_error", permanent=False
    )
    assert indexer_sqs.classify_failure(unreachable) == indexer_sqs.Failure(
        "results_queue_error", permanent=False
    )
    assert indexer_sqs.classify_job_queue_failure(SQLAlchemyError("gone")) == indexer_sqs.Failure(
        "database_error", permanent=False
    )


@pytest.mark.parametrize(
    ("seam", "code"),
    [
        pytest.param("send", "results_queue_error", id="a-publish-on-the-results-queue"),
        pytest.param("delete", "job_queue_error", id="an-acknowledgement-on-the-job-queue"),
        pytest.param("attributes", "job_queue_error", id="a-policy-read-on-the-job-queue"),
    ],
)
async def test_each_queue_failure_is_logged_under_the_queue_it_involved(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    storage: StubStorage,
    caplog: pytest.LogCaptureFixture,
    seam: str,
    code: str,
) -> None:
    """Three call sites, one classifier: the log's code says which channel broke.

    All three failures are the same kind of exception — a ``ClientError`` from a
    queue that refused the call — so nothing about the exception says which queue
    it came from; the call site does, and that is what the code repeats. Nothing
    is published for any of the three, and only the duplicate delivery had
    anything to acknowledge, which the queue refused.
    """
    refused = ClientError({"Error": {"Code": "ServiceUnavailable", "Message": "later"}}, "Boom")
    if seam == "send":
        client.send_failure = refused
    elif seam == "delete":
        ledger.seed(_JOB_KEY, JobStatus.COMPLETED)

        async def refuse_delete(**kwargs: Any) -> dict[str, Any]:
            raise refused

        client.delete_message = refuse_delete  # type: ignore[method-assign]
    else:
        storage.failure = TransientStorageError("b2 said 503")

        async def refuse_attributes(**kwargs: Any) -> dict[str, Any]:
            raise refused

        client.get_queue_attributes = refuse_attributes  # type: ignore[method-assign]
    client.script([_message(_body())])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    text = "\n".join(record.getMessage() for record in caplog.records)
    assert code in text
    assert client.sent == []
    assert client.deleted == []


# ── Permanent and transient failures ──────────────────────────────────────────


@pytest.mark.parametrize(
    ("failure", "code", "seam", "faces_detected"),
    [
        pytest.param(
            ObjectNotFound("gone"), "object_not_found", "storage", 0, id="object-not-found"
        ),
        pytest.param(
            InvalidImageError("not a photo"), "invalid_image", "detector", 0, id="invalid-image"
        ),
        pytest.param(
            IncompatibleVectorError("another model"),
            "incompatible_vector",
            "matcher",
            1,
            id="incompatible-index",
        ),
    ],
)
async def test_a_permanent_failure_publishes_a_terminal_result_and_is_acknowledged(
    consumer: JobConsumer,
    client: FakeSqsClient,
    storage: StubStorage,
    detector: StubDetector,
    matcher: StubMatcher,
    ledger: FakeLedger,
    failure: BaseException,
    code: str,
    seam: str,
    faces_detected: int,
) -> None:
    """The failure's own code reaches Events, and only then is the message deleted.

    ``IncompatibleVectorError`` is here with the pipeline's own failures because
    it is permanent for the same reason (R50): no redelivery changes which
    vectors are stored. It carries neither ``code`` nor ``permanent``, so this arm
    is what turns it into a code — an handler that only read ``exc.code`` would
    lose the job to an ``AttributeError`` instead.
    """
    _fail_at(seam, storage, detector, matcher, failure)
    client.script([_message(_body())])

    await consumer.poll_once()

    result = _only_result(client)
    assert result["status"] == "failed"
    assert result["error"] == code
    assert result["job_key"] == _JOB_KEY
    # A failure in retrieval or detection counted nobody; one in matching ran
    # after the detector had answered, and the count it knew is published.
    assert result["faces_detected"] == faces_detected
    assert result["matches"] == []
    assert client.deleted == ["rh-1"]
    assert ledger.failed == [(_JOB_KEY, client.sent[0][0])]
    assert consumer.counters.published == 1


@pytest.mark.parametrize(
    ("failure", "seam"),
    [
        pytest.param(TransientStorageError("b2 said 503"), "storage", id="transient-storage"),
        # The credential refusal, which used to be on the permanent side of this
        # pair and is the case that made a rotation discard photos: it published
        # a terminal ``failed`` result and deleted the message on the first
        # delivery, so a ten-second outage removed every in-flight photo with no
        # redelivery and nothing in the DLQ. It is here now because what has to
        # change for it to succeed is a credential an operator repairs — see
        # ``s3.storage.AccessDenied``, which argues the polarity in full.
        pytest.param(AccessDenied("the credential was refused"), "storage", id="access-denied"),
        pytest.param(DecoderOutOfMemoryError("no room"), "detector", id="decoder-out-of-memory"),
        pytest.param(InferenceError("dlib failed"), "detector", id="inference"),
        pytest.param(SQLAlchemyError("the database is gone"), "matcher", id="database"),
        pytest.param(RuntimeError("something nobody typed"), "matcher", id="unclassified"),
    ],
)
async def test_a_transient_failure_publishes_nothing_and_is_left_for_redelivery(
    consumer: JobConsumer,
    client: FakeSqsClient,
    storage: StubStorage,
    detector: StubDetector,
    matcher: StubMatcher,
    ledger: FakeLedger,
    failure: BaseException,
    seam: str,
) -> None:
    """Nothing is sent, nothing is deleted, and nothing is recorded as done.

    ``InferenceError`` is the arm R50 asks for: it carries no ``code`` and no
    ``permanent``, and it is transient because inference fails for reasons about
    the worker rather than about the photo. The unclassified failure takes the
    same stance the storage adapter documents — a permanent mark would discard
    the photo silently, while a retry that cannot succeed ends in the DLQ where a
    person sees it. ``AccessDenied`` is the newest member and the one that shows
    what the stance is worth: it used to be permanent, and the message it
    discarded was discarded on its first delivery, before anyone could see that
    the refusal was a credential someone was midway through rotating.
    """
    _fail_at(seam, storage, detector, matcher, failure)
    client.script([_message(_body())])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert ledger.failed == []
    assert ledger.completed == []
    assert consumer.counters.retried == 1


async def test_a_failure_after_detection_reports_the_faces_it_counted(
    consumer: JobConsumer, client: FakeSqsClient, detector: StubDetector, matcher: StubMatcher
) -> None:
    """A job that failed during matching still says how many faces were found.

    The count is the caller's to pass — the contract does not cross-check it
    against the matches — so a terminal result assembled without it would report
    zero beside a photo the detector did read.
    """
    detector.faces = [_face(), _face()]
    matcher.failure = IncompatibleVectorError("another model")
    client.script([_message(_body())])

    await consumer.poll_once()

    result = _only_result(client)
    assert result["status"] == "failed"
    assert result["faces_detected"] == 2


# ── Messages that never became jobs ───────────────────────────────────────────


@pytest.mark.parametrize(
    ("body", "code"),
    [
        pytest.param("not json at all", "invalid_message", id="not-json"),
        pytest.param("[]", "invalid_message", id="not-an-object"),
        pytest.param(
            json.dumps({**_job().model_dump(), "schema_version": "2.0"}),
            "unknown_schema_version",
            id="unknown-version",
        ),
        pytest.param(
            json.dumps(
                {**_job().model_dump(), "bucket": "https://b2.example.com/?X-Amz-Signature=dead"}
            ),
            "invalid_message",
            id="signed-url-in-the-location",
        ),
    ],
)
async def test_a_body_that_is_not_a_job_is_neither_published_nor_deleted(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    detector: StubDetector,
    caplog: pytest.LogCaptureFixture,
    body: str,
    code: str,
) -> None:
    """There is nobody to tell and nothing to correlate, so the message goes to the DLQ.

    A result carries ``job_key``, ``event_id`` and ``photo_id`` as required
    fields, and an unparsed body holds none of them — so the choice is not
    "publish or retry" but "leave it for redrive and log a bounded reason". The
    log carries the failure's ``code``, which is what an operator counts; for an
    unknown version the failure's own bounded version echo is what separates "we
    do not speak your version" from "your body is garbage".
    """
    client.script([_message(body)])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert ledger.claims == []
    assert detector.calls == []
    assert consumer.counters.refused == 1
    text = "\n".join(record.getMessage() for record in caplog.records)
    assert code in text


async def test_an_unknown_version_is_logged_with_the_version_it_carried(
    consumer: JobConsumer, client: FakeSqsClient, caplog: pytest.LogCaptureFixture
) -> None:
    """The version echo is the whole point of that failure's type.

    An operator reading "we do not speak your version" during a rolling deploy
    needs the version the producer sent, and the failure quotes it only when it is
    version-shaped and only up to its own cap.
    """
    client.script([_message(json.dumps({**_job().model_dump(), "schema_version": "3.1.4"}))])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    text = "\n".join(record.getMessage() for record in caplog.records)
    assert "3.1.4" in text
    assert "unknown_schema_version" in text


async def test_a_refused_body_never_reaches_a_log_line(
    consumer: JobConsumer, client: FakeSqsClient, caplog: pytest.LogCaptureFixture
) -> None:
    """The reason is logged; the body is not, and neither is anything in it.

    A producer's body can hold a base64 photo or a signed URL, and pydantic's
    stock rendering of a validation failure echoes the input it refused. The
    refusal is logged by the code the contract gave it, so no part of the body
    can arrive at a log through this path.
    """
    signed_url = "https://b2.example.com/p.jpg?X-Amz-Signature=deadbeefcafebabe"
    client.script([_message(json.dumps({"schema_version": "1.0", "object_key": signed_url}))])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    text = "\n".join(record.getMessage() for record in caplog.records)
    assert "X-Amz-Signature" not in text
    assert "deadbeefcafebabe" not in text
    assert "invalid_message" in text


@pytest.mark.parametrize(
    ("seam", "type_name", "code"),
    [
        pytest.param("failure", "ObjectNotFound", "object_not_found", id="a-terminal-failure"),
        pytest.param(
            "transient", "TransientStorageError", "transient_storage_error", id="a-retried-failure"
        ),
        pytest.param("send", "ClientError", "results_queue_error", id="a-publish-failure"),
    ],
)
async def test_a_failure_is_logged_by_type_and_code_and_never_by_its_message(
    consumer: JobConsumer,
    client: FakeSqsClient,
    storage: StubStorage,
    caplog: pytest.LogCaptureFixture,
    seam: str,
    type_name: str,
    code: str,
) -> None:
    """A caller's exception is named, never printed — on every path that logs one.

    The message of a failure raised underneath this service is caller text of any
    shape: a library's error can quote a URL, and pydantic's stock rendering of a
    validation failure echoes the input it refused. So each of the three places
    that reports a failure — a terminal one, one being retried, one the results
    queue refused — carries the type and the code, and a sentinel carried by the
    exception must not appear anywhere in the log.
    """
    signed_url = "https://b2.example.com/p.jpg?X-Amz-Signature=feedfacecafe"
    if seam == "failure":
        storage.failure = ObjectNotFound(f"the object {signed_url} is not there")
    elif seam == "transient":
        storage.failure = TransientStorageError(f"storage said {signed_url} is unavailable")
    else:
        client.send_failure = ClientError(
            {"Error": {"Code": "ServiceUnavailable", "Message": signed_url}}, "SendMessage"
        )
    client.script([_message(_body())])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    text = "\n".join(record.getMessage() for record in caplog.records)
    assert type_name in text
    assert code in text
    assert "X-Amz-Signature" not in text
    assert "feedfacecafe" not in text


async def test_a_logged_job_key_is_bounded(
    consumer: JobConsumer, client: FakeSqsClient, caplog: pytest.LogCaptureFixture
) -> None:
    """The correlation key is caller text with no length bound, so a log line cuts it.

    It is repeated because an operator needs to find the job; it is bounded
    because a producer's key is as long as the producer likes, and a log line is
    not where a 200 KiB string should land.
    """
    long_key = "evt:" + "e" * 300 + "/photo:x"
    client.script([_message(_body(job_key=long_key))])
    client.send_failure = ClientError(
        {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "SendMessage"
    )

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    text = "\n".join(record.getMessage() for record in caplog.records)
    assert long_key not in text
    assert "evt:" in text


# ── The key the ledger can hold ───────────────────────────────────────────────


def test_the_ledger_s_key_bound_is_stated_in_the_model_and_fits_a_btree() -> None:
    """The schema says how long a key may be — the limit btree used to discover.

    ``String(n)`` counts characters, and one character is up to four bytes in
    UTF-8, so the bound's byte worst case is what has to fit the index: a key past
    it is refused *inside* ``claim_job``, where the failure is a ``SQLAlchemyError``
    that reads as ``database_error``/transient. Measured against the deployment's
    own PostgreSQL 16, an incompressible 2736-byte key fails with "index row size
    2752 exceeds btree version 4 maximum 2704" — long before any 256 KiB message
    cap — so the number the schema states is the number an operator's key has to
    respect, not one SQS or the contract already enforces.
    """
    column = ProcessedJob.__table__.c.job_key

    assert isinstance(column.type, String), "the bound is the type, not a comment"
    assert column.type.length == JOB_KEY_MAX_CHARS
    assert JOB_KEY_MAX_CHARS * 4 < 2704, "the byte worst case must fit a btree page"
    # Not tighter than what this service is actually sent: the key's own
    # convention is two UUIDs, and a log record already repeats 128 characters of
    # one — a bound below that would refuse keys the deployment can read.
    assert len(_JOB_KEY) < JOB_KEY_MAX_CHARS
    assert observability.MAX_CORRELATION_IN_LOG < JOB_KEY_MAX_CHARS


@pytest.mark.parametrize(
    "key",
    [
        pytest.param("evt:" + "e" * (JOB_KEY_MAX_CHARS - len("evt:")), id="ascii-at-the-bound"),
        pytest.param("\U0001d11e" * JOB_KEY_MAX_CHARS, id="four-byte-characters-at-the-bound"),
    ],
)
async def test_a_job_key_at_the_bound_is_accepted_and_claimed(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger, key: str
) -> None:
    """A key of exactly the bound is a key this ledger has room for, and it runs.

    The bound is stated in characters, as ``varchar(n)`` is, so the second arm is
    the byte worst case the model's comment is about — 512 four-byte characters,
    2048 bytes — and it is accepted for the same reason an ASCII key is: the
    limit refuses what the index cannot hold, not what merely looks long.
    """
    assert len(key) == JOB_KEY_MAX_CHARS
    client.script([_message(_body(job_key=key))])

    await consumer.poll_once()

    assert ledger.claims and ledger.claims[0][0] == key
    assert client.deleted == ["rh-1"]
    assert consumer.counters.refused == 0
    assert _only_result(client)["status"] == "completed"


async def test_a_job_key_over_the_bound_is_refused_before_the_database_sees_it(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    sessions: StubSessionFactory,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """An over-long key is a contract failure, not a database error.

    The measured path this replaces: a key past the btree limit reaches
    ``claim_job``, PostgreSQL refuses the row, and ``classify_failure`` reads the
    ``SQLAlchemyError`` as ``database_error``/transient — so every delivery is
    repeated, the last one counts a DLQ event, the message dies in the dead-letter
    queue with no ``failed`` result ever published, and the code points an
    operator at the database rather than at the key that caused it.

    The refusal happens before the claim instead, in the contract's own
    vocabulary, so the operator reads the bound and the field rather than a
    database error. Nothing is published and nothing is deleted: the job cannot
    be keyed, so it can never be recorded as done, and the message is left for
    redrive — the same treatment every other message this deployment cannot read
    gets.
    """
    key = "evt:" + "e" * (JOB_KEY_MAX_CHARS - len("evt:") + 1)
    assert len(key) == JOB_KEY_MAX_CHARS + 1, "one character over is the boundary to test"
    client.script([_message(_body(job_key=key))])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    assert ledger.claims == [], "the claim was not attempted"
    assert sessions.opened == 0, "no session was opened for a message this ledger cannot key"
    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.refused == 1
    assert consumer.counters.retried == 0, (
        "the refusal is permanent, not a transient database error"
    )
    text = "\n".join(record.getMessage() for record in caplog.records)
    assert "invalid_message" in text
    assert "JobKeyTooLongError" in text
    assert str(JOB_KEY_MAX_CHARS) in text, "the log names the bound an operator acts on"
    assert key not in text, "the key is caller text and is not repeated"


def test_an_over_long_job_key_is_a_permanent_contract_failure() -> None:
    """The refusal's polarity is the contract family's: permanent, like a bad body.

    Delivering a key this deployment cannot store again cannot teach it how to
    store one, so the failure is refused rather than retried — the stance the
    whole contract family takes, and the vocabulary it uses.
    """
    error = indexer_sqs.JobKeyTooLongError(
        f"job_key is {JOB_KEY_MAX_CHARS + 1} characters, over the {JOB_KEY_MAX_CHARS} this "
        f"deployment can key a job by"
    )

    assert isinstance(error, ContractError), "the consumer catches it as the contract's own"
    assert error.code == "invalid_message"
    assert error.permanent is True


# ── Idempotency ───────────────────────────────────────────────────────────────


async def test_a_duplicate_delivery_of_a_completed_job_is_acknowledged_without_reprocessing(
    consumer: JobConsumer,
    client: FakeSqsClient,
    storage: StubStorage,
    detector: StubDetector,
    ledger: FakeLedger,
) -> None:
    """The row already says the job is done, so this delivery is only an ack.

    This is the crash window between publishing a result and deleting its
    message: SQS redelivers, the ledger answers ``completed``, and a second
    result — which Events would have to tolerate anyway — is not sent the second
    time.
    """
    ledger.seed(_JOB_KEY, JobStatus.COMPLETED)
    client.script([_message(_body())])

    await consumer.poll_once()

    assert client.sent == []
    assert storage.references == []
    assert detector.calls == []
    assert client.deleted == ["rh-1"]
    assert consumer.counters.duplicates == 1


async def test_a_duplicate_delivery_of_a_failed_job_is_acknowledged_the_same_way(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """A terminal failure is as final as a success: the code already went to Events.

    Retrying it would publish a second ``failed`` result for a job whose
    classification was permanent, which is the one thing a retry cannot change.
    """
    ledger.seed(_JOB_KEY, JobStatus.FAILED)
    client.script([_message(_body())])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == ["rh-1"]
    assert consumer.counters.duplicates == 1


async def test_a_job_still_in_flight_elsewhere_is_left_on_the_queue(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage, ledger: FakeLedger
) -> None:
    """Another worker holds the claim, so this delivery is not an acknowledgement.

    Deleting it would drop the job if that worker died; leaving it costs one
    redelivery, and by then the row will be terminal or stale. The row here was
    claimed seconds ago, well inside the configured window.
    """
    ledger.seed(_JOB_KEY, JobStatus.PROCESSING, age_seconds=1.0)
    client.script([_message(_body())])

    await consumer.poll_once()

    assert client.deleted == []
    assert client.sent == []
    assert storage.references == []
    # The window is the deployment's visibility timeout, not the code's default
    # of 60 — read now from the configuration rather than as a literal, and
    # reduced by the gap between this delivery's receive and its claim (the
    # tests above pin that arithmetic exactly).
    ((_, _, _, window),) = ledger.claims
    assert window == pytest.approx(11.0, abs=0.5)


async def test_a_skipped_in_flight_delivery_at_the_redrive_limit_is_a_dlq_event(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """The delivery another worker's claim turns away is counted when it is the last.

    Nothing is published for it — the job is someone else's to finish — and
    nothing is deleted either, so if redrive has no deliveries left the message
    goes to the DLQ with nobody told. That is the outcome the DLQ alarm watches
    for, and a skip is the one path to it with no failure to report.
    """
    ledger.seed(_JOB_KEY, JobStatus.PROCESSING)
    client.redrive_policy = _redrive_policy(2)
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.dlq_events == 1
    assert consumer.counters.duplicates == 0


async def test_a_database_failure_rolls_the_session_back_before_the_terminal_write(
    consumer: JobConsumer,
    client: FakeSqsClient,
    matcher: StubMatcher,
    sessions: StubSessionFactory,
    ledger: FakeLedger,
) -> None:
    """A failure that aborted the transaction is cleared before the ledger is written.

    PostgreSQL refuses every statement after one fails until the transaction is
    rolled back, and the terminal mark is a statement: without the rollback the
    row would keep its ``processing`` claim while Events had already been told
    the job failed. The rollback is the difference, and it is asserted where it
    happens — on the session the ledger was handed.
    """
    matcher.failure = SQLAlchemyError("the connection was lost")
    client.redrive_policy = _redrive_policy(2)
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    (session,) = sessions.handed_out
    assert session.rollback.await_count == 1
    assert ledger.failed == [(_JOB_KEY, client.sent[0][0])]
    assert consumer.counters.dlq_events == 1


async def test_an_in_flight_row_older_than_the_visibility_window_is_reprocessed(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """A claim older than the processing window no longer represents a live job.

    The visibility timeout is the deployment's own statement of how long a job
    may take: once SQS has redelivered the message, the row left behind is
    evidence of a worker that is gone, and the delivery in hand is the one that
    has to finish the job.
    """
    ledger.seed(_JOB_KEY, JobStatus.PROCESSING, age_seconds=3600.0)
    client.script([_message(_body())])

    await consumer.poll_once()

    assert ledger.claims[0][:3] == (_JOB_KEY, _EVENT_ID, _PHOTO_ID)
    assert ledger.claims[0][3] == pytest.approx(11.0, abs=0.5)
    assert len(client.sent) == 1
    assert client.deleted == ["rh-1"]


async def test_a_redelivery_one_visibility_window_after_the_receive_is_claimed(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    clock: _Clock,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The instant SQS may redeliver is the instant the claim must stop protecting the job.

    SQS measures the visibility window from the receive; the claim is written
    later — a parse, a session, and in a wide batch a wait for a slot — so a
    window measured from the claim runs long by that gap. A redelivery arriving
    exactly one window after the receive then finds a row that still looks
    fresh, is refused as "in flight", and spends one of the deliveries the
    redrive policy allows; at an even ``maxReceiveCount`` the last delivery is
    spent here and the job never runs again.

    The row is seeded exactly one window old at the moment this delivery claims
    it, and the gap is moved by hand: real microseconds are the whole difference
    between the two rules, so a test that let them be real would be a coin flip
    rather than a test.
    """
    ledger.clock = clock.monotonic
    _gap_before_the_claim(monkeypatch, clock, seconds=0.75)
    ledger.seed(_JOB_KEY, JobStatus.PROCESSING, age_seconds=11.0 - 0.75)
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    ((job_key, event_id, photo_id, window),) = ledger.claims
    assert (job_key, event_id, photo_id) == (_JOB_KEY, _EVENT_ID, _PHOTO_ID)
    # The visibility timeout less the gap: the window SQS is measuring, anchored
    # where SQS anchors it. The literal 11.0 is the settings fixture's.
    assert window == pytest.approx(11.0 - 0.75)
    # And the claim is taken, which is what the arithmetic is for: the redelivery
    # runs the job rather than being turned away as someone else's.
    assert len(client.sent) == 1
    assert client.deleted == ["rh-1"]


async def test_a_claim_made_past_the_visibility_window_protects_nothing(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    clock: _Clock,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A message that waited longer than the window for a slot has no protection left.

    SQS's window started when it handed the message over, which is *before* that
    wait, so by the time this claim is written SQS is already entitled to
    redeliver it. The window handed on is zero rather than negative — the same
    statement, without an interval that runs backwards.
    """
    _gap_before_the_claim(monkeypatch, clock, seconds=20.0)
    client.script([_message(_body())])

    await consumer.poll_once()

    assert ledger.claims[0][3] == 0.0


async def test_the_claim_is_taken_before_the_photo_is_fetched(
    consumer: JobConsumer, client: FakeSqsClient, log: list[str], ledger: FakeLedger
) -> None:
    """The ledger is written first, so two deliveries cannot both do the work.

    Order matters: a download before the claim would let a duplicate delivery
    start the expensive half before being recognised as one.
    """
    client.script([_message(_body())])

    await consumer.poll_once()

    assert log.index(f"claim:{_JOB_KEY}") < log.index(
        f"download:s3://{_BUCKET}/events/{_EVENT_ID}/{_PHOTO_ID}.jpg"
    )


# ── The last delivery before the dead-letter queue ────────────────────────────


async def test_the_last_delivery_makes_a_transient_failure_terminal(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage, ledger: FakeLedger
) -> None:
    """On the delivery that redrive will not repeat, Events is told the job failed.

    The message is *not* deleted: redrive still carries the payload to the DLQ so
    an operator keeps the evidence, which is why the rule is "never delete before
    publishing" rather than "always delete after publishing". The terminal result
    carries the transient failure's own code — the reason the job never succeeded
    is what Events is being told.
    """
    client.redrive_policy = _redrive_policy(2)
    storage.failure = TransientStorageError("b2 said 503")
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    result = _only_result(client)
    assert result["status"] == "failed"
    assert result["error"] == "transient_storage_error"
    assert client.deleted == []
    assert ledger.failed == [(_JOB_KEY, client.sent[0][0])]
    assert consumer.counters.dlq_events == 1


async def test_a_delivery_short_of_the_last_one_stays_transient(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage
) -> None:
    """The redrive policy has deliveries left, so the job is simply retried.

    Publishing a terminal result now would tell Events a job failed that SQS is
    about to try again.
    """
    client.redrive_policy = _redrive_policy(3)
    storage.failure = TransientStorageError("b2 said 503")
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    assert client.attributes_asked == 1
    assert consumer.counters.retried == 1
    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.dlq_events == 0


async def test_a_queue_without_a_redrive_policy_has_no_last_delivery(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage
) -> None:
    """No DLQ configured means no delivery is special, whatever its receive count.

    Without a redrive policy the message is redelivered until retention expires,
    so there is no last attempt to announce a failure on and a retry is still a
    retry.
    """
    client.redrive_policy = None
    storage.failure = TransientStorageError("b2 said 503")
    client.script([_message(_body(), receive_count=50)])

    await consumer.poll_once()

    assert storage.references, "the job ran: this is about the outcome, not about skipping it"
    assert consumer.counters.retried == 1
    assert client.sent == []
    assert consumer.counters.dlq_events == 0


async def test_a_redrive_policy_that_cannot_be_read_is_not_guessed_at(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage
) -> None:
    """A policy this module cannot parse is treated as no policy, never as a count of one.

    Guessing the terminal count downward would publish a terminal result on a
    delivery redrive was still going to repeat.
    """
    client.redrive_policy = "not json at all"
    storage.failure = TransientStorageError("b2 said 503")
    client.script([_message(_body(), receive_count=9)])

    await consumer.poll_once()

    assert client.attributes_asked == 1, "the policy was read — and then refused"
    assert consumer.counters.retried == 1
    assert client.sent == []
    assert consumer.counters.dlq_events == 0


async def test_an_unparseable_body_at_its_last_delivery_is_counted_as_a_dlq_event(
    consumer: JobConsumer, client: FakeSqsClient
) -> None:
    """Nothing is published for it either way, but the DLQ event is what an alarm reads."""
    client.redrive_policy = _redrive_policy(2)
    client.script([_message("not json at all", receive_count=2)])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.dlq_events == 1


async def test_a_delivery_with_no_receive_count_is_not_treated_as_the_last_one(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage
) -> None:
    """An absent count is unknown, and unknown is not the last delivery.

    The attribute is asked for on every receive, but a response that omits it —
    a proxy, a stub, a client that stopped requesting it — must not be read as
    "this is the final attempt": guessing upward would publish a terminal result
    for a job redrive was still going to retry. The queue's policy allows exactly
    one delivery here, so a missing count read as ``1`` would escalate on a
    delivery nobody said was the last.
    """
    client.redrive_policy = _redrive_policy(1)
    storage.failure = TransientStorageError("b2 said 503")
    message = _message(_body())
    del message["Attributes"]
    client.script([message])

    await consumer.poll_once()

    assert client.sent == []
    assert consumer.counters.retried == 1
    assert consumer.counters.dlq_events == 0


async def test_a_publish_failure_on_the_last_delivery_is_a_dlq_event(
    consumer: JobConsumer, client: FakeSqsClient
) -> None:
    """The results queue is the last delivery's other failure, and it is counted too.

    Nothing can be published — the channel that would carry the terminal result
    is the one that just failed — so the message is left, redrive collects it,
    and the DLQ event is the only thing that tells an operator.
    """
    client.redrive_policy = _redrive_policy(2)
    client.send_failure = ClientError(
        {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "SendMessage"
    )
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.dlq_events == 1


async def test_the_redrive_policy_is_read_once_and_not_per_message(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage
) -> None:
    """The queue's policy is a deployment fact, so it is fetched once and kept.

    One call per message would be one API request per job for a value that only
    changes when someone reconfigures the queue.
    """
    client.redrive_policy = _redrive_policy(2)
    storage.failure = TransientStorageError("b2 said 503")
    client.script(
        [_message(_body(), receipt="rh-1")],
        [_message(_body(), receipt="rh-2")],
        [_message(_body(), receipt="rh-3")],
    )

    await consumer.poll_once()
    await consumer.poll_once()
    await consumer.poll_once()

    assert client.attributes_asked == 1


# ── The success path ──────────────────────────────────────────────────────────


async def test_a_completed_job_publishes_the_count_the_matches_and_its_own_result_id(
    consumer: JobConsumer,
    client: FakeSqsClient,
    storage: StubStorage,
    detector: StubDetector,
    matcher: StubMatcher,
    sessions: StubSessionFactory,
    engine: object,
    settings: Config,
    ledger: FakeLedger,
) -> None:
    """The success path hands over what the stages found, and records where it went.

    ``faces_detected`` is passed rather than left to its default: the contract
    does not cross-check it against ``matches``, so a call that forgot it would
    publish zero beside real matches and nothing would notice. The photo is
    fetched from the bucket the message names, the detection runs against the
    injected engine and settings, and the row keeps the id SQS gave the result.
    """
    detector.faces = [_face(), _face(), _face()]
    matcher.matches = [Match(user_id=_USER, distance=0.19)]
    client.script([_message(_body())])

    await consumer.poll_once()

    assert storage.references == [f"s3://{_BUCKET}/events/{_EVENT_ID}/{_PHOTO_ID}.jpg"]
    assert detector.calls == [(storage.image, engine, settings)]
    assert matcher.calls == [(detector.faces, settings)]
    assert sessions.opened == 1

    result = _only_result(client)
    assert result["status"] == "completed"
    assert result["faces_detected"] == 3
    assert result["matches"] == [{"user_id": str(_USER), "distance": 0.19}]
    assert result["error"] is None
    assert result["job_key"] == _JOB_KEY
    assert result["event_id"] == _EVENT_ID
    assert result["photo_id"] == _PHOTO_ID
    assert client.deleted == ["rh-1"]
    assert ledger.completed == [(_JOB_KEY, client.sent[0][0])]
    assert consumer.counters.published == 1


async def test_a_photo_with_no_faces_still_publishes_a_completed_result(
    consumer: JobConsumer, client: FakeSqsClient, detector: StubDetector, matcher: StubMatcher
) -> None:
    """Zero faces is an answer, and it is published — not skipped.

    A result that is never sent reads to Events as "still pending", which is the
    one thing the contract's publish-for-every-terminal-outcome rule exists to
    prevent.
    """
    detector.faces = []
    client.script([_message(_body())])

    await consumer.poll_once()

    result = _only_result(client)
    assert result["status"] == "completed"
    assert result["faces_detected"] == 0
    assert result["matches"] == []
    assert matcher.calls and matcher.calls[0][0] == []


async def test_the_published_result_parses_back_through_the_contract(
    consumer: JobConsumer, client: FakeSqsClient
) -> None:
    """What leaves the consumer is what Events' reader accepts, field for field."""
    client.script([_message(_body())])

    await consumer.poll_once()

    (_, body) = client.sent[0]
    result = parse_results_queue_message(body)
    assert result.job_key == _JOB_KEY
    assert result.event_id == _EVENT_ID
    assert result.photo_id == _PHOTO_ID
    assert result.schema_version == SCHEMA_VERSION


# ── Concurrency and the event loop ────────────────────────────────────────────


async def test_worker_concurrency_bounds_simultaneous_jobs(
    consumer: JobConsumer, client: FakeSqsClient, storage: StubStorage, settings: Config
) -> None:
    """No more jobs run at once than the deployment allows.

    The batch is larger than the bound and the storage stub would happily overlap,
    so an unbounded implementation reaches 5 here; the semaphore holds it at 2.
    The probe is entered in the retrieval stub, which runs before detection and
    matching — a bound that wrapped only the detection would let every download
    start at once.
    """
    probe = ConcurrencyProbe()
    storage.concurrency = probe
    storage.delay = 0.05
    client.script([_message(_body(photo_id=f"photo-{i}"), receipt=f"rh-{i}") for i in range(5)])

    await consumer.poll_once()

    assert settings.worker_concurrency == 2
    assert probe.peak == 2


async def test_detection_runs_off_the_event_loop(
    consumer: JobConsumer, client: FakeSqsClient, detector: StubDetector
) -> None:
    """The blocking dlib call is pushed to a thread, so the consumer keeps polling.

    The stub is synchronous and records the thread it ran on; the loop's own
    thread is recorded here. If the stage ran inline they would be the same
    thread, and a batch of slow jobs would stop the consumer from receiving at
    all.
    """
    detector.delay = 0.02
    client.script([_message(_body())])
    loop_thread = threading.get_ident()

    await consumer.poll_once()

    assert detector.threads
    assert all(ident != loop_thread for ident in detector.threads)


async def test_a_job_that_never_returns_is_abandoned_and_the_poll_returns(
    client: FakeSqsClient,
    storage: StubStorage,
    engine: object,
    sessions: StubSessionFactory,
    detector: StubDetector,
    matcher: StubMatcher,
    settings: Config,
) -> None:
    """One job cannot hold the batch open: the bound is what keeps this worker receiving.

    A batch is one ``gather``, so a job that never comes back would leave
    ``poll_once`` — and the loop above it — waiting for ever. The process would
    go on answering its metrics port while consuming nothing, and no alert would
    move: the scrape target's ``up`` stays green, and ``stop`` cannot interrupt a
    job, being a flag read between polls. Under the bound the job is abandoned,
    nothing is published for it and nothing is acknowledged, and the next poll
    happens.

    The bound here is one second against a retrieval that would sleep thirty, so
    the assertion is about the poll returning rather than about a stopwatch.
    """
    consumer = JobConsumer(
        client=client,
        settings=settings.model_copy(update={"job_timeout_seconds": 1}),
        storage=storage,
        engine=engine,
        session_factory=sessions,
    )
    storage.delay = 30.0
    client.script([_message(_body())], [])

    started = time.monotonic()
    assert await consumer.poll_once() == 1
    elapsed = time.monotonic() - started

    assert elapsed < 5.0, f"the poll waited {elapsed:.1f}s for a job bound at 1s"
    assert consumer.counters.retried == 1
    assert client.sent == [], "a job nobody finished must not be reported as done"
    assert client.deleted == [], "and its message stays for redelivery"
    # Still receiving: the loop's next poll is served from the queue.
    assert await consumer.poll_once() == 0


def test_a_timed_out_job_has_a_category_of_its_own_and_is_retryable() -> None:
    """``job_timeout``, not ``unclassified_error``: the bound is anticipated.

    An operator reading the failure split needs to know how often the bound is
    what ended a job — that is the number that says the bound is too short, or a
    dependency is too slow — and a job that ran out of time is worth another
    delivery for the same reason an inference failure is.
    """
    assert indexer_sqs.classify_failure(TimeoutError()) == indexer_sqs.Failure(
        "job_timeout", permanent=False
    )


def test_each_job_is_published_through_its_own_publisher_object(consumer: JobConsumer) -> None:
    """Two jobs get two publishers — the object is where a result id is held.

    This is asserted on the objects rather than on an interleaving because the
    interleaving is not observable: a send's assignment and the read that
    follows it happen in one step of the event loop, so even a single shared
    adapter would answer correctly today, and no double can force another job's
    send between them. What *is* observable, and what actually removes the
    dependence on that subtlety, is that the adapter belongs to one job: a
    shared one would make the row's id a function of timing rather than of the
    publish it belongs to.
    """
    assert consumer._new_publisher() is not consumer._new_publisher()


def _sent_message_id(client: FakeSqsClient, photo_id: str) -> str:
    """The id SQS answered with for the result whose body carries ``photo_id``."""
    matching = [
        message_id for message_id, body in client.sent if json.loads(body)["photo_id"] == photo_id
    ]
    assert len(matching) == 1, f"expected one result for {photo_id}, saw {len(matching)}"
    return matching[0]


async def test_two_concurrent_jobs_each_record_their_own_result_id(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """Each job's row keeps the id of the result that job published.

    Measured against the exact id the send answered with, not against a shape the
    body implies: the assertion that the id belongs to *this* job's result is the
    point, and a prefix both results share would satisfy a weaker one. That the
    two jobs publish through different objects is a separate claim, asserted on
    the objects in the test above — a shared adapter would answer correctly under
    this interleaving, so nothing here can be made to fail on it.
    """
    client.script(
        [
            _message(_body(photo_id="photo-a", job_key="evt:e1/photo:photo-a"), receipt="rh-a"),
            _message(_body(photo_id="photo-b", job_key="evt:e2/photo:photo-b"), receipt="rh-b"),
        ]
    )

    await consumer.poll_once()

    recorded = dict(ledger.completed)
    assert set(recorded) == {"evt:e1/photo:photo-a", "evt:e2/photo:photo-b"}
    assert recorded["evt:e1/photo:photo-a"] == _sent_message_id(client, "photo-a")
    assert recorded["evt:e2/photo:photo-b"] == _sent_message_id(client, "photo-b")
    assert recorded["evt:e1/photo:photo-a"] != recorded["evt:e2/photo:photo-b"]


# ── The loop's own robustness ─────────────────────────────────────────────────


async def test_a_failure_before_anything_is_published_is_a_dlq_event_on_the_last_delivery(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """A delivery the handler could not even claim is counted when it is the last one.

    The ledger being unreachable is the case that matters: a database outage
    makes ``claim_job`` raise for every message, so nothing is ever published and
    every message climbs towards the DLQ. On the delivery redrive will not
    repeat, this is the only place that outcome is visible — nothing was
    published for it, so no other counter moves and no result carries the news.
    """

    async def refuse(*args: Any, **kwargs: Any) -> bool:
        raise SQLAlchemyError("the connection was lost")

    monkeypatch.setattr(indexer_sqs, "claim_job", refuse)
    client.redrive_policy = _redrive_policy(2)
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.retried == 1
    assert consumer.counters.dlq_events == 1


async def test_a_failed_delete_of_a_settled_job_is_not_a_dlq_event(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """The other direction: a delete that fails leaves a job Events already heard about.

    The message does end up on the DLQ if the delete keeps failing — but the job
    was settled and its result published, so a DLQ event would be a false alarm
    for the one thing that counter exists to say: that a photo reached the DLQ
    with nobody told. The delete absorbs its own refusal, so it cannot reach the
    handler's catch-all and be counted as one.
    """
    ledger.seed(_JOB_KEY, JobStatus.COMPLETED)
    client.redrive_policy = _redrive_policy(2)

    async def refuse_delete(**kwargs: Any) -> dict[str, Any]:
        raise ClientError(
            {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "DeleteMessage"
        )

    client.delete_message = refuse_delete  # type: ignore[method-assign]
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    assert client.deleted == []
    assert consumer.counters.duplicates == 1
    assert consumer.counters.retried == 1
    assert consumer.counters.dlq_events == 0


async def test_a_ledger_that_will_not_take_the_row_leaves_the_message(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The terminal write failing must not cost an acknowledgement.

    The result has been published by then, so deleting the message would lose the
    job the row never recorded as done — the redelivery is what runs it again,
    and a second result is the price of publish-then-mark under an at-least-once
    queue. What this module owes in that window is a report rather than a raise:
    the failure is absorbed where it happens, so it cannot reach the handler's
    catch-all and be mistaken for a delivery nothing was announced for.
    """

    async def refuse(*args: Any, **kwargs: Any) -> None:
        raise SQLAlchemyError("the connection was lost")

    monkeypatch.setattr(indexer_sqs, "mark_job_completed", refuse)
    client.redrive_policy = _redrive_policy(2)
    client.script([_message(_body(), receive_count=2)])

    await consumer.poll_once()

    assert len(client.sent) == 1, "the result still goes out"
    assert consumer.counters.published == 1
    assert client.deleted == [], "the message must stay: the row says nothing"
    assert consumer.counters.retried == 1
    assert consumer.counters.dlq_events == 0, (
        "Events was told — this is not an unannounced DLQ event"
    )


async def test_a_job_key_reused_for_another_photo_is_not_acknowledged(
    consumer: JobConsumer, client: FakeSqsClient, ledger: FakeLedger
) -> None:
    """A second photo under a used key is neither run nor deleted.

    The ledger is keyed by the producer's ``job_key``, and two photos can arrive
    under one key. Acknowledging the second as a duplicate of the first would
    delete a photo nothing was ever published about — the silent loss this
    consumer exists to prevent — so the row's own identities are compared, the
    difference is logged with both of them, and the message is left for redrive
    to carry to the DLQ where it can be seen.
    """
    ledger.seed(_JOB_KEY, JobStatus.COMPLETED, photo_id="another-photo-id")
    client.script([_message(_body())])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.duplicates == 0
    assert consumer.counters.reused_keys == 1


async def test_a_reused_key_is_logged_with_both_identities_bounded(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The collision is reported with what it takes to find both photos.

    An operator needs the key and the two identity pairs to see which photos
    collided; all of them are caller text with no length bound, so each is cut
    before it is repeated.
    """
    arriving_event = "e" * 300
    ledger.seed(_JOB_KEY, JobStatus.COMPLETED, photo_id="recorded-photo")
    client.script([_message(_body(event_id=arriving_event))])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    text = "\n".join(record.getMessage() for record in caplog.records)
    assert "reused_job_key" in text
    assert "recorded-photo" in text
    assert arriving_event not in text
    assert "eee..." in text


async def test_a_failure_the_handler_did_not_expect_does_not_stop_the_consumer(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """One unclassifiable failure must not take the queue consumer down with it.

    The ledger is down here, which is a real failure raised from outside the
    pipeline's own try block; the loop finishes the batch and the next poll still
    works. Nothing is published and nothing is deleted, so the job survives to be
    retried.
    """
    client.script([_message(_body())])

    async def refuse(*args: Any, **kwargs: Any) -> bool:
        raise SQLAlchemyError("the connection was lost")

    # Patched where the consumer looks it up: the fixture installed the fake's
    # bound method as the module attribute, so replacing the attribute on the
    # fake would leave the consumer calling the method it captured.
    monkeypatch.setattr(indexer_sqs, "claim_job", refuse)

    received = await consumer.poll_once()

    assert received == 1
    assert client.deleted == []
    assert client.sent == []
    assert consumer.counters.retried == 1


async def test_a_message_with_no_body_is_refused_rather_than_raised_on(
    consumer: JobConsumer, client: FakeSqsClient
) -> None:
    """A message dict without a body is unparseable, not a crash.

    It cannot be a job, so it takes the same path as a body that is not JSON:
    nothing published, nothing deleted, one bounded log line.
    """
    client.script([_message(None)])

    await consumer.poll_once()

    assert client.sent == []
    assert client.deleted == []
    assert consumer.counters.refused == 1


# ── The scan a late registration asks for ─────────────────────────────────────


def _presences(client: FakeSqsClient) -> list[PresenceMessage]:
    """Every body the client was handed, read back as the presence it has to be.

    Through the contract's own parser, like the results above: the claim is that
    what the worker puts on the results queue is what the consumer reads, and a
    body built by hand could satisfy an assertion this cannot. The parser accepts
    either type that rides this queue, so the presence check is explicit — a
    result published for a scan is the one substitution that would still parse.
    """
    parsed = [parse_results_queue_message(body) for _, body in client.sent]
    assert all(isinstance(message, PresenceMessage) for message in parsed), parsed
    return [message for message in parsed if isinstance(message, PresenceMessage)]


async def test_a_scan_request_is_handled_without_the_ledger_ever_seeing_it(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    sessions: StubSessionFactory,
    users: StubUsers,
    scanner: StubScanner,
    settings: Config,
) -> None:
    """The branch is before the claim: a scan request is read, scanned and answered, and never keyed.

    ``processed_jobs`` is keyed by ``job_key`` and a scan request has none — the
    contract does not give it one, because nothing about a registration
    correlates with a photograph's job. Put through the job path it would be
    claimed under a string the message does not carry, so the claim is the thing
    this test asserts *never happened*, and the work it does instead is the point
    of the message: read the user, scan the stored faces, publish one presence for
    each photograph found, and acknowledge only then.

    The presence is read back through the contract rather than asserted on the
    stub, because the publish is the half that leaves this process: it carries
    the event, the photograph and the user the scan found, and the distance the
    scan reported, and it rides the same results queue a result does.
    """
    users.seed(_SCAN_USER)
    scanner.found = [(_SCAN_EVENT, _SCAN_PHOTO, 0.12)]
    client.script([_message(_scan_body())])

    await consumer.poll_once()

    assert ledger.claims == [], "a scan request has no job_key for the ledger to claim"
    assert ledger.completed == [] and ledger.failed == []
    assert sessions.opened == 1, "one session serves the read, the scan and nothing else"
    assert users.asked == [_SCAN_USER]
    # The vector is the registration's and the settings are the deployment's —
    # the two things a scan is a function of — so a worker that scanned a
    # default vector, or with its own notion of the identity, fails here.
    assert scanner.calls == [(sessions.handed_out[0], users.rows[_SCAN_USER].embedding, settings)]

    (presence,) = _presences(client)
    assert (presence.event_id, presence.photo_id, presence.user_id) == (
        _SCAN_EVENT,
        _SCAN_PHOTO,
        _SCAN_USER,
    )
    assert presence.distance == pytest.approx(0.12)
    assert presence.schema_version == SCHEMA_VERSION
    assert client.deleted == ["rh-1"], "acknowledged — but only once the presence was published"


async def test_a_scan_publishes_one_presence_per_photograph_it_found(
    consumer: JobConsumer, client: FakeSqsClient, users: StubUsers, scanner: StubScanner
) -> None:
    """One message per photograph, in the scan's own order, and the delete after the last one.

    The scan has already collapsed a photograph's faces to one entry at its best
    distance (``indexer/retroactive.py``), so a row here *is* a photograph: the
    worker neither collapses nor deduplicates the rows it is handed, and a second
    rule over evidence it cannot see would hide the day that stage's rule
    changed. What the order of operations pins is the job path's own guarantee —
    the acknowledgement is the last thing that happens, so a presence that never
    left is never lost.
    """
    users.seed(_SCAN_USER)
    scanner.found = [
        (_SCAN_EVENT, _SCAN_PHOTO, 0.08),
        (_SCAN_EVENT, f"{_SCAN_PHOTO}-b", 0.21),
        ("evt-3", "photo-3", 0.33),
    ]
    client.script([_message(_scan_body())])

    await consumer.poll_once()

    published = _presences(client)
    assert [(p.event_id, p.photo_id, p.distance) for p in published] == scanner.found
    assert {p.user_id for p in published} == {_SCAN_USER}
    assert [len(batch) for batch in client.sent_batches] == [3], (
        f"three presences ride one call, not {client.calls}"
    )
    publishes = [index for index, call in enumerate(client.calls) if call == "send_batch"]
    assert client.calls.index("delete") > max(publishes), (
        f"the delete did not follow the last publish: {client.calls}"
    )


async def test_a_scan_publishes_more_presences_than_one_batch_holds_in_two_calls(
    consumer: JobConsumer, client: FakeSqsClient, users: StubUsers, scanner: StubScanner
) -> None:
    """Eleven photographs are two queue calls, not eleven.

    A scan's length is the number of photographs the user was found in, and
    nothing bounds it: the whole table of stored faces is what it searches. One
    ``send_message`` per photograph made that length a serial round trip each —
    five thousand photographs is minutes of them — so the scan ran past the
    bound on its own job, was cancelled mid-loop, and the redelivery after the
    visibility window re-ran it from the first photograph to fail the same way.
    The count of calls is what pins the fix; the split is what pins the maximum
    SQS takes in one, since a batch of eleven would be refused outright.

    The tail is a batch of one here, and it is published by the flush the scan
    makes before it acknowledges: a held-back last presence would be a scan that
    answered with one photograph missing and was deleted anyway.
    """
    users.seed(_SCAN_USER)
    scanner.found = [
        (_SCAN_EVENT, f"{_SCAN_PHOTO}-{index}", 0.1 + index / 100) for index in range(11)
    ]
    client.script([_message(_scan_body())])

    await consumer.poll_once()

    assert [len(batch) for batch in client.sent_batches] == [10, 1]
    published = _presences(client)
    assert [(p.event_id, p.photo_id) for p in published] == [
        (_SCAN_EVENT, f"{_SCAN_PHOTO}-{index}") for index in range(11)
    ], "the order the scan returned is the order the queue was handed"
    assert client.deleted == ["rh-1"], "the tail went out before the request was acknowledged"


async def test_a_scan_whose_second_batch_was_refused_deletes_nothing(
    consumer: JobConsumer,
    client: FakeSqsClient,
    users: StubUsers,
    scanner: StubScanner,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A batch that landed in part is a scan that has not answered, so nothing is acknowledged.

    ``SendMessageBatch`` reports the entries it would not take in a ``Failed``
    list instead of refusing the call, so a half-applied batch is something the
    caller has to notice for itself — and it must, because the request's rule is
    about every presence: the ones in the refused batch are photographs a
    waiting user is never told about, and acknowledging the request would delete
    the only thing that remembers to send them. The redelivery re-runs the scan
    whole, which is what makes a partial batch safe: a presence is upserted onto
    its own row downstream, so republishing one corrects a distance rather than
    adding a match.

    The first batch landed — ten of the eleven presences are on the queue — and
    the test asserts the request is still where a redelivery will find it.
    """
    users.seed(_SCAN_USER)
    scanner.found = [
        (_SCAN_EVENT, f"{_SCAN_PHOTO}-{index}", 0.1 + index / 100) for index in range(11)
    ]
    client.refused_batch = 2
    client.script([_message(_scan_body())])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    assert [len(batch) for batch in client.sent_batches] == [10, 1]
    assert len(client.sent) == 10, "the refused entry never reached the queue"
    assert client.deleted == [], "a presence is unsent, so the request is not acknowledged"
    assert consumer.counters.published == 0, "a scan is not a completed publication"
    assert consumer.counters.retried == 1
    text = "\n".join(record.getMessage() for record in caplog.records)
    assert indexer_sqs.RESULTS_QUEUE_ERROR in text, "the failure is named for the queue it was from"


async def test_a_scan_that_finds_no_photograph_is_still_acknowledged(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    users: StubUsers,
    scanner: StubScanner,
) -> None:
    """An empty answer is an answer, and the request that asked for it is finished.

    A user in no stored photograph is the *common* case rather than an edge one —
    a registration before the first event, or one whose face resembles nothing
    already indexed — and it is the case where an acknowledgement made
    conditional on the scan's rows would be invisible: no presence is published
    either way, so nothing else here would move. What the failure would look like
    is a scan request redelivered to the account's redrive limit and carried to
    the dead-letter queue, with an empty answer for an operator to find and no
    counter to say so.

    So the delete is asserted beside the silence, and the scan is asserted to
    have run: a worker that skipped a user with no matches would pass on the
    other two, which is the one shape this test has to tell apart from the
    correct one.
    """
    users.seed(_SCAN_USER)
    scanner.found = []
    client.script([_message(_scan_body())])

    await consumer.poll_once()

    assert scanner.calls, "the scan ran; it found nothing, which is a result"
    assert client.sent == []
    assert client.deleted == ["rh-1"], "an empty answer still finishes the request"
    assert ledger.claims == []
    assert consumer.counters.retried == 0, "and nothing is left for another delivery"


async def test_a_scan_request_for_a_user_who_is_gone_is_acknowledged(
    consumer: JobConsumer,
    client: FakeSqsClient,
    ledger: FakeLedger,
    users: StubUsers,
    scanner: StubScanner,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A request naming nobody who is registered is not an error — and not a retry.

    The user their request is about no longer exists: the registration can be
    replaced or removed between the API's write and this delivery, and there is
    nothing left to scan. Redelivering it cannot bring the row back, so the
    message is acknowledged and the reason is logged; leaving it on the queue
    would spend every delivery the redrive policy allows on a user who is gone,
    and put a scan request in the dead-letter queue with nothing wrong with it.

    The counters are asserted on both sides of the line because "not an error"
    has to be observable: nothing is refused and nothing is deferred. The
    request is still a message this consumer took and answered.
    """
    client.script([_message(_scan_body())])

    with caplog.at_level(logging.INFO):
        await consumer.poll_once()

    assert users.asked == [_SCAN_USER], "the read was made, and it is what found nobody"
    assert scanner.calls == [], "nothing is scanned for a user who is not registered"
    assert client.sent == []
    assert client.deleted == ["rh-1"]
    assert ledger.claims == []
    assert consumer.counters.refused == 0, "a missing user is not a refused message"
    assert consumer.counters.retried == 0, "and not one worth another delivery"
    text = "\n".join(record.getMessage() for record in caplog.records)
    assert str(_SCAN_USER) in text, "an operator reading the log needs the user it named"


async def test_a_scan_for_a_user_registered_under_another_pipeline_publishes_nothing(
    consumer: JobConsumer,
    client: FakeSqsClient,
    users: StubUsers,
    scanner: StubScanner,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A vector from another model or preprocessing is not ranked — the distance would mean nothing.

    The registration records the identity triple that produced its vector, and
    this deployment searches the event faces written under its own. When the two
    differ — the settings moved between the registration and the scan, which a
    deploy in that window makes possible — every distance the scan returned would
    be a number between two pipelines, and a false presence is worse than a
    missed one: Events attaches it to a real photograph and a presence cannot be
    withdrawn. So the scan is not run at all, the refusal is logged, and the
    message is acknowledged, because no redelivery can change what is stored:
    registering again is the only path back (``docs/model-upgrade.md`` §8).

    The row the test seeds is the deployed identity in everything but the jitter
    count — which is part of the recorded preprocessing version, and on its own
    enough to make the two vectors incomparable.
    """
    users.seed(_SCAN_USER, preprocessing_version="1.0+det=hog+jit=50")
    scanner.found = [(_SCAN_EVENT, _SCAN_PHOTO, 0.12)]
    client.script([_message(_scan_body())])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    assert scanner.calls == [], "the vector was not ranked against another pipeline's faces"
    assert client.sent == []
    assert client.deleted == ["rh-1"], "acknowledged: re-registering is what fixes this"
    records = [record for record in caplog.records if record.levelno == logging.WARNING]
    assert any(str(_SCAN_USER) in record.getMessage() for record in records), (
        "the skip is an operator's only evidence of it"
    )


async def test_a_scan_whose_presence_could_not_be_published_deletes_nothing(
    consumer: JobConsumer,
    client: FakeSqsClient,
    users: StubUsers,
    scanner: StubScanner,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A batch the queue refuses outright leaves the message for redelivery.

    A refusal of the call rather than of an entry, which is the other half of
    what a batch can answer: nothing from it reached the queue, and the message
    still may not be acknowledged — it is deleted only after the last publish
    succeeded, and the scan is retried as a whole rather than resumed. That is
    safe by construction rather than by luck: the consumer upserts a presence
    onto its own row, so a redelivery republishes what did land and corrects it
    instead of duplicating it. The counter is the operator's half of the same
    fact — deferred, not refused — and the log names the queue that failed.

    A worker that acknowledged the message here would drop every presence the
    batch held, and nothing would ever report them.
    """

    async def refuse_the_batch(**kwargs: Any) -> dict[str, Any]:
        raise ClientError(
            {"Error": {"Code": "ServiceUnavailable", "Message": "try later"}}, "SendMessageBatch"
        )

    users.seed(_SCAN_USER)
    scanner.found = [(_SCAN_EVENT, _SCAN_PHOTO, 0.08), (_SCAN_EVENT, f"{_SCAN_PHOTO}-b", 0.21)]
    client.send_message_batch = refuse_the_batch  # type: ignore[method-assign]
    client.script([_message(_scan_body())])

    with caplog.at_level(logging.WARNING):
        await consumer.poll_once()

    assert client.sent == [], "nothing reached the queue"
    assert client.deleted == [], "nothing is acknowledged while a presence is unsent"
    assert consumer.counters.published == 0, "a scan is not a completed publication"
    assert consumer.counters.retried == 1
    text = "\n".join(record.getMessage() for record in caplog.records)
    assert indexer_sqs.RESULTS_QUEUE_ERROR in text
