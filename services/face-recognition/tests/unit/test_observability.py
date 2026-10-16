"""Unit tests for the observability layer: what a record carries, and what a metric may name.

This suite is cross-cutting on purpose — it spans the API process and the queue
consumer — so it sits beside the other two root modules rather than under a
package. Everything it drives is driven in this process: a job through the real
:class:`~indexer.sqs.JobConsumer` with its stages doubled, a registration through
the real app with its engine and JWKS doubled, and the real ``/metrics`` route.

Four properties are the subject, and each one is something earlier tasks in this
plan measured the hard way.

**A job is followable.** The three values a job is known by — ``event_id``,
``photo_id`` and ``job_key`` — are stamped on every record written while that job
is in flight, so one job can be grepped across the five stages that run it:
receive, retrieval, inference, matching and publication.

**A record is bounded and closed.** Stamping repeats caller text, so it cuts it
first: ``job_key`` is a producer's string with no length bound in the contract,
and a log line is not where a 200 KiB key should land. The serialisation writes a
closed set of fields, so neither a value smuggled into a record's extras nor an
exception's own text can reach the line at all. Both are asserted against the
*serialised* record rather than the object, because the line is what leaves the
process.

**The leaks are adversarial.** An exception carrying a signed URL, a job whose
``object_key`` is one, a credential inside a reference's userinfo, photo bytes, an
embedding, a complete JWT: the fixtures hand over the hostile shape rather than a
clean one, and every hygiene test carries a positive control — the failure's code
or the job's key *is* in the log — so none of them can pass by logging nothing.

**A metric label is bounded by design.** ``job_key`` and ``object_key`` are
unbounded caller text and neither can be a label; a failure category is drawn
from a closed vocabulary with an ``other`` bucket for anything outside it, so
feeding the metrics a thousand invented categories cannot widen the label set.
The consumer's counters are *exported* rather than counted a second time, which
is what keeps one number from disagreeing with itself.
"""

from __future__ import annotations

import asyncio
import contextlib
import io
import json
import logging
import re
import socket
import time
from pathlib import Path
from types import SimpleNamespace
from typing import TYPE_CHECKING, Any
from unittest.mock import AsyncMock
from uuid import UUID

import cv2
import httpx2 as httpx
import jwt
import numpy as np
import pytest
from botocore.exceptions import BotoCoreError, ClientError
from conftest import (
    API_IMPORT_PROBE_LOGGER,
    API_IMPORT_PROBE_MESSAGE,
    record_from_a_freshly_imported_api,
)
from cryptography.hazmat.primitives.asymmetric import rsa
from fastapi.testclient import TestClient
from prometheus_client import REGISTRY
from pydantic import ValidationError
from sqlalchemy.exc import SQLAlchemyError
from sqlalchemy.ext.asyncio import AsyncSession

import database.repositories
import indexer.inference
import indexer.pipeline
import main
import observability
import s3.exceptions
import schemas.messages
import worker
from api import signup
from auth.middleware import UNAUTHENTICATED_PATHS
from config import Config, config
from indexer import sqs as indexer_sqs
from indexer.inference import EMBEDDING_DIM, DetectedFace, InferenceError
from indexer.pipeline import InvalidImageError
from indexer.sqs import ConsumerCounters, JobConsumer
from s3.storage import (
    BucketNotAllowed,
    ObjectNotFound,
    S3Storage,
    TransientStorageError,
)
from schemas.messages import SCHEMA_VERSION, ContractError, JobMessage, Match

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Callable, Iterable, Iterator

    from cryptography.hazmat.primitives.asymmetric.rsa import RSAPrivateKey, RSAPublicKey
    from fastapi import FastAPI

pytestmark = pytest.mark.unit

# ── The job, and the five stages that run it ──────────────────────────────────

_EVENT_ID = "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
_PHOTO_ID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"
_JOB_KEY = f"evt:{_EVENT_ID}/photo:{_PHOTO_ID}"
_BUCKET = "smartdrive-event-photos"
_USER = UUID("3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90")

# The stages one job passes through, as the records name them. Every one has to
# be findable for a job, or "grep one job across the pipeline" is only true of
# the stages that happened to be remembered.
_STAGES = ("receive", "retrieval", "inference", "matching", "publication")

# The metrics this task is specified to expose, as the exposition spells them.
_RECEIVED = "face_recognition_jobs_received_total"
_COMPLETED = "face_recognition_jobs_completed_total"
_DURATION = "face_recognition_job_processing_seconds"
_FACES = "face_recognition_faces_detected_total"
_MATCHES = "face_recognition_matches_total"
_FAILURES = "face_recognition_failures_total"
_RETRIES = "face_recognition_retries_total"
_DLQ = "face_recognition_dlq_events_total"

_NAMED_METRICS = (
    _RECEIVED,
    _COMPLETED,
    _DURATION,
    _FACES,
    _MATCHES,
    _FAILURES,
    _RETRIES,
    _DLQ,
)

# Every counter the consumer keeps, and the metric each is exported as. The
# pairing is the point of the collector: the dataclass holds the one number and
# the metric reads it, rather than the two being incremented side by side.
_EXPORTED_COUNTERS = {
    _RECEIVED: "received",
    "face_recognition_results_published_total": "published",
    "face_recognition_duplicate_deliveries_total": "duplicates",
    _RETRIES: "retried",
    "face_recognition_messages_refused_total": "refused",
    "face_recognition_reused_job_keys_total": "reused_keys",
    _DLQ: "dlq_events",
}

# A signed URL as Backblaze hands one over: the credential a log must not carry.
_SIGNED_URL = (
    "https://s3.us-west-004.backblazeb2.com/smartdrive-event-photos/p.jpg"
    "?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE"
    "&X-Amz-Signature=deadbeefcafebabe0123456789"
)
# A reference can carry its credential in the userinfo, before any bucket name.
_USERINFO_CREDENTIAL = "AKIAIOSFODNN7EXAMPLE:topsecretapplicationkey"

_SUB = "9f8c1e2a-7b3d-4c5e-8f01-2a3b4c5d6e7f"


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


def _message(body: str | None = None, *, receipt: str = "rh-1") -> dict[str, Any]:
    """One SQS message as ``receive_message`` hands it over.

    Only ``ApproximateReceiveCount`` is carried, because it is the only system
    attribute the receive asks for: the count is what decides the last delivery.
    """
    attributes: dict[str, str] = {"ApproximateReceiveCount": "1"}
    message: dict[str, Any] = {
        "MessageId": f"sender-{receipt}",
        "ReceiptHandle": receipt,
        "Attributes": attributes,
    }
    if body is not None:
        message["Body"] = body
    return message


def _face(*, embedding: np.ndarray | None = None) -> DetectedFace:
    return DetectedFace(
        embedding=np.ones(EMBEDDING_DIM, dtype=np.float32) if embedding is None else embedding,
    )


# ── Reading what was written ──────────────────────────────────────────────────


def _serialised(records: Iterable[logging.LogRecord]) -> str:
    """Every record as the line it becomes, which is what leaves the process.

    The object is not the subject: a field nothing renders is a field nothing
    leaks, and a formatter that rendered a record's whole ``__dict__`` would leak
    everything any ``extra`` ever carried. So every assertion about what a record
    does or does not contain is made against the serialisation.
    """
    return "\n".join(observability.format_record(record) for record in records)


def _for_job(records: Iterable[logging.LogRecord], **fields: str) -> list[logging.LogRecord]:
    """The records that carry ``fields``, which is how one job is followed."""
    return [
        record
        for record in records
        if all(getattr(record, name, None) == value for name, value in fields.items())
    ]


def _rendered(value: bytes | np.ndarray) -> list[str]:
    """Every shape ``value`` takes when it lands somewhere it must not.

    Bytes reach a log line as an interpolated ``b'\\x89PNG...'``, as hex, or as a
    list of integers; a vector reaches one through numpy's own rendering, which
    differs between the float32 a face carries and the float64 the flow checks.
    """
    if isinstance(value, (bytes, bytearray)):
        raw = bytes(value)
        return [repr(raw), raw.hex(), str(list(raw[:32]))]
    vector = np.asarray(value)
    return [
        repr(vector),
        str(vector),
        str(vector.tolist()[:8]),
        repr(np.asarray(vector, dtype=np.float32)),
    ]


def _sample(name: str, labels: dict[str, str] | None = None) -> float:
    """A metric's current value, or 0.0 when no series exists for it at all."""
    value = REGISTRY.get_sample_value(name, labels or {})
    return 0.0 if value is None else value


def _labels(name: str) -> set[str]:
    """Every label value the exposition carries for one metric name."""
    return {
        value
        for family in REGISTRY.collect()
        for sample in family.samples
        if sample.name == name
        for value in sample.labels.values()
    }


def _label_names() -> set[str]:
    """Every label *name* the exposition carries, across every metric."""
    return {
        label
        for family in REGISTRY.collect()
        for sample in family.samples
        for label in sample.labels
    }


def _metric_names() -> set[str]:
    """Every metric name the exposition carries, as the exposition spells them."""
    return {sample.name for family in REGISTRY.collect() for sample in family.samples}


def _families() -> set[str]:
    """Every metric family name, which is where a histogram's own name lives."""
    return {family.name for family in REGISTRY.collect()}


def _serialised_metrics() -> str:
    """The exposition as a scraper would receive it."""
    return observability.render_metrics().decode()


# ── Doubles: the queue, the stages, the ledger ────────────────────────────────


class FakeSqsClient:
    """The queue seam: scripted batches, recorded sends, a readable call log."""

    def __init__(self) -> None:
        self.batches: list[list[dict[str, Any]]] = []
        self.received: list[dict[str, Any]] = []
        self.sent: list[str] = []
        self.deleted: list[str] = []
        self.send_failure: BaseException | None = None

    def script(self, *batches: list[dict[str, Any]]) -> None:
        self.batches.extend(batches)

    async def receive_message(self, **kwargs: Any) -> dict[str, Any]:
        self.received.append(kwargs)
        await asyncio.sleep(0)  # a real receive suspends; a stop has to be able to fire
        if not self.batches:
            return {}
        return {"Messages": self.batches.pop(0)}

    async def send_message(self, **kwargs: Any) -> dict[str, Any]:
        if self.send_failure is not None:
            raise self.send_failure
        self.sent.append(str(kwargs["MessageBody"]))
        return {"MessageId": f"msg-{len(self.sent)}"}

    async def delete_message(self, **kwargs: Any) -> dict[str, Any]:
        self.deleted.append(str(kwargs["ReceiptHandle"]))
        return {}

    async def get_queue_attributes(self, **kwargs: Any) -> dict[str, Any]:
        return {"Attributes": {}}


class StubStorage:
    """The retrieval seam: the object's bytes, or the failure under test."""

    def __init__(self) -> None:
        self.image = b"\xff\xd8\xff\xe0the bytes of a photo"
        self.failure: BaseException | None = None
        self.references: list[str] = []

    async def download_image(self, storage_reference: str) -> bytes:
        self.references.append(storage_reference)
        if self.failure is not None:
            raise self.failure
        return self.image


class StubDetector:
    """Stands in for ``detect_faces`` — synchronous, as the blocking dlib call is."""

    def __init__(self, faces: list[DetectedFace] | None = None) -> None:
        self.faces = [_face()] if faces is None else faces
        self.failure: BaseException | None = None

    def __call__(self, image_bytes: bytes, *, engine: Any, settings: Any) -> list[DetectedFace]:
        if self.failure is not None:
            raise self.failure
        return list(self.faces)


class StubMatcher:
    """Stands in for ``match_faces``: the matches, or the failure under test."""

    def __init__(self, matches: list[Match] | None = None) -> None:
        self.matches = list(matches or [])
        self.failure: BaseException | None = None

    async def __call__(self, session: AsyncSession, faces: Any, *, settings: Any) -> list[Match]:
        if self.failure is not None:
            raise self.failure
        return list(self.matches)


class StubSessionFactory:
    """Sessions for the ledger and the matcher — both of which are stubbed too."""

    def __call__(self) -> Any:
        return self._session()

    @contextlib.asynccontextmanager
    async def _session(self) -> AsyncIterator[AsyncSession]:
        yield AsyncMock(spec=AsyncSession)


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture
def settings() -> Config:
    """Configuration whose values are all distinct from the code's defaults."""
    return Config(
        sqs_job_queue_url="http://localhost:4566/000000000000/jobs-under-test",
        sqs_results_queue_url="http://localhost:4566/000000000000/results-under-test",
        sqs_max_messages=3,
        sqs_wait_time_seconds=7,
        sqs_visibility_timeout_seconds=11,
        worker_concurrency=2,
        match_max_distance=0.6,
        match_neighbours=5,
        s3_allowed_buckets=[_BUCKET],
        jwks_url="http://test/jwks",
    )


@pytest.fixture
def ledger(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    """The ledger, reduced to what a consumer needs: a claim that always wins."""
    marked: list[str] = []

    async def claim(session: Any, job_key: str, event_id: str, photo_id: str, **_: Any) -> bool:
        return True

    async def mark(session: Any, job_key: str, **_: Any) -> None:
        marked.append(job_key)

    async def absent(session: Any, job_key: str) -> None:
        return None

    monkeypatch.setattr(indexer_sqs, "claim_job", claim)
    monkeypatch.setattr(indexer_sqs, "mark_job_completed", mark)
    monkeypatch.setattr(indexer_sqs, "mark_job_failed", mark)
    monkeypatch.setattr(indexer_sqs, "existing_job", absent)
    return marked


@pytest.fixture
def queue() -> FakeSqsClient:
    """The SQS client, named for what it stands in for rather than for its type."""
    return FakeSqsClient()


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


@pytest.fixture(autouse=True)
def unbound_afterwards() -> Iterator[None]:
    """Leave the process-global counter binding the way the process found it.

    Building a consumer binds its counters, and the binding is process-wide
    because that is what a worker process is: one consumer, one set of numbers.
    A test therefore has to put it back, or a test that reads a counter would be
    reading the consumer some earlier test built — and the order the file happens
    to be in would be part of the result.
    """
    yield
    observability.export_consumer_counters(None)


@pytest.fixture
def consumer_factory(
    queue: FakeSqsClient,
    settings: Config,
    detector: StubDetector,
    matcher: StubMatcher,
    ledger: list[str],
) -> Callable[..., JobConsumer]:
    """The consumer under test, with every collaborator the caller did not name doubled.

    The ledger and the two pipeline stages are stubbed here rather than by each
    test: what is under test is what the consumer writes down about a job, not
    what a stage makes of a photo, and a test that ran a real stage over a stub's
    bytes would fail for a reason that has nothing to do with its assertions.
    """

    def build(**overrides: Any) -> JobConsumer:
        named: dict[str, Any] = {
            "storage": StubStorage(),
            "engine": object(),
            "session_factory": StubSessionFactory(),
        }
        named.update(overrides)
        return JobConsumer(client=queue, settings=settings, **named)

    return build


@pytest.fixture
def consumer(consumer_factory: Callable[..., JobConsumer], storage: StubStorage) -> JobConsumer:
    return consumer_factory(storage=storage)


# ── A job is followable: the correlation on every record ──────────────────────


def test_every_record_emitted_while_a_job_is_in_flight_carries_its_correlation(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The three values a job is known by are on the records, not in a caller's head.

    Two different loggers, because the point of stamping rather than passing is
    that a record written by a module that has never heard of the job still
    carries it.
    """
    with caplog.at_level(logging.DEBUG):
        logging.getLogger("indexer.sqs").info("before the job")
        with observability.correlation(event_id=_EVENT_ID, photo_id=_PHOTO_ID, job_key=_JOB_KEY):
            logging.getLogger("indexer.sqs").info("receive")
            logging.getLogger("s3.storage").warning("retrieval")
        logging.getLogger("indexer.sqs").info("after the job")

    before, first, second, after = caplog.records
    for record in (first, second):
        assert (record.event_id, record.photo_id, record.job_key) == (
            _EVENT_ID,
            _PHOTO_ID,
            _JOB_KEY,
        )
    # Outside the job the fields are absent rather than empty: a reader greps a
    # value, and an empty one would match every record this service writes.
    for record in (before, after):
        assert not hasattr(record, "event_id")
        assert not hasattr(record, "job_key")


async def test_a_record_emitted_by_another_stage_carries_the_correlation_of_the_job_it_serves(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The mechanism belongs to the record, not to the caller: a stage logs and is stamped.

    The retrieval stage's own refusal is used because it is real, needs no
    network — the allow-list is checked before any client is built — and is a
    record this service's observability module never touches.
    """
    with caplog.at_level(logging.DEBUG):
        with observability.correlation(event_id=_EVENT_ID, photo_id=_PHOTO_ID, job_key=_JOB_KEY):
            with pytest.raises(BucketNotAllowed):
                await S3Storage(max_size_bytes=config.max_image_size_bytes).download_image(
                    "s3://a-bucket-that-is-not-ours/key.jpg"
                )
        logging.getLogger("indexer.sqs").info("outside the job again")

    from_retrieval = [record for record in _for_job(caplog.records, job_key=_JOB_KEY)]
    # The positive control: the stage's own record is in the capture, so the
    # assertions below are not passing over a log that was never written.
    ours = [record for record in from_retrieval if record.name == "s3.storage"]
    assert len(ours) == 1
    assert ours[0].event_id == _EVENT_ID
    assert ours[0].photo_id == _PHOTO_ID
    # And the stamping is the record's, not a module's: botocore's own chatter,
    # written while the client for this job was being built, carries it too.
    assert any(record.name.startswith("botocore") for record in from_retrieval)
    assert caplog.records[-1].name == "indexer.sqs"
    assert not hasattr(caplog.records[-1], "job_key")


async def test_a_record_emitted_off_the_event_loop_carries_the_correlation_too(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Inference runs on a thread, and a thread inherits the job it is working for.

    ``asyncio.to_thread`` copies the context, so the dlib call — the one stage
    that does not run on the loop — writes records that can still be followed
    back to their job.
    """
    with caplog.at_level(logging.DEBUG):
        with observability.correlation(event_id=_EVENT_ID, photo_id=_PHOTO_ID, job_key=_JOB_KEY):
            await asyncio.to_thread(logging.getLogger("indexer.pipeline").info, "detection")

    (record,) = _for_job(caplog.records, job_key=_JOB_KEY)
    assert record.event_id == _EVENT_ID
    assert record.photo_id == _PHOTO_ID


def test_the_correlation_carries_no_name_outside_the_three_it_defines() -> None:
    """A user id is not a correlation, and the signature is what says so.

    Only the three names exist; anything else a caller reaches for is refused
    where it is handed over, rather than stamped on every record the job goes on
    to write.
    """
    with pytest.raises(TypeError):
        observability.correlation(  # type: ignore[call-arg]
            event_id=_EVENT_ID, user_id=str(_USER)
        )


def test_a_correlation_value_is_bounded_where_it_is_stamped(
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Stamping repeats caller text, so it cuts it first.

    ``job_key`` is a producer's string and the contract puts no bound on it: a
    key that arrives 151,831 characters long — the length this codebase has
    measured in a key-position echo — must not become the length of every record
    written about that job.
    """
    enormous = "evt:" + "k" * 151_831

    with caplog.at_level(logging.DEBUG):
        with observability.correlation(job_key=enormous):
            logging.getLogger("indexer.sqs").info("a record about an enormous key")

    (record,) = caplog.records
    assert enormous not in record.job_key
    assert len(record.job_key) <= observability.MAX_CORRELATION_IN_LOG + 3
    line = observability.format_record(record)
    assert enormous not in line
    assert len(line) < 1_000


def test_the_serialised_record_is_a_closed_set_of_fields() -> None:
    """What reaches the line is decided here, so a caller's extra cannot smuggle one in.

    An ``extra`` is how an unbounded value would arrive — the key-position echo
    that reached 151,831 characters arrived exactly that way — and an exception
    is the other, since its own text is where a credential, a host or a signed
    URL lives. Neither is rendered; the exception is named by its type, which is
    the one fact about it a reader acts on.
    """
    logger = logging.getLogger("indexer.sqs")
    record = logger.makeRecord(
        "indexer.sqs",
        logging.ERROR,
        __file__,
        1,
        "a failure was classified (code=%s)",
        ("object_not_found",),
        (FetchError, FetchError(f"could not fetch {_SIGNED_URL}"), None),
        extra={"signed_url": _SIGNED_URL, "user_id": str(_USER)},
    )

    line = observability.format_record(record)
    payload = json.loads(line)

    assert payload["message"] == "a failure was classified (code=object_not_found)"
    assert payload["level"] == "ERROR"
    assert payload["logger"] == "indexer.sqs"
    assert payload["error"] == "FetchError"
    # The two shapes a leak would take, and neither is a field the line has.
    assert _SIGNED_URL not in line
    assert str(_USER) not in line
    assert "signed_url" not in payload
    assert "user_id" not in payload


def test_the_serialised_record_bounds_a_message_no_matter_how_long_it_is() -> None:
    """A line is bounded by construction, so no single record carries a body into a log.

    This is the second half of the rule the correlation follows: modules cut what
    they interpolate, and the serialisation cuts what is left, because a
    formatter is the last place a 200 KiB string can still be stopped.
    """
    logger = logging.getLogger("indexer.sqs")
    record = logger.makeRecord(
        "indexer.sqs", logging.INFO, __file__, 1, "%s", ("m" * 200_000,), None
    )

    line = observability.format_record(record)

    assert len(line) < observability.MAX_MESSAGE_IN_LOG + 1_000
    assert "m" * 200_000 not in line


def test_a_correlation_field_a_caller_attached_is_bounded_where_it_is_rendered() -> None:
    """The bound belongs to the line, not to the context that usually sets these.

    ``correlation`` bounds what it stamps, but it is not the only writer of those
    attribute names: an ``extra`` sets them too, and ``logging`` only refuses to
    overwrite one that is already there — so the fields are unprotected exactly
    where nothing has set them yet, which is every record written outside a job.
    What makes the bound real is that the serialisation applies it as well, to
    every field it copies, at the moment it copies it.
    """
    enormous = "k" * 200_000
    logger = logging.getLogger("indexer.sqs")

    for field in ("event_id", "photo_id", "job_key", "stage"):
        record = logger.makeRecord(
            "indexer.sqs", logging.INFO, __file__, 1, "a job", None, None, extra={field: enormous}
        )
        line = observability.format_record(record)

        # Present and bounded, not dropped: a field that vanished would satisfy a
        # length assertion and lose the one thing a reader greps for.
        assert json.loads(line)[field] == "k" * observability.MAX_CORRELATION_IN_LOG + "..."
        assert enormous not in line
        assert len(line) < 300, f"{field} made the line {len(line)} characters"


def test_a_log_call_whose_arguments_do_not_fit_its_message_still_makes_a_bounded_line() -> None:
    """The formatter is total: a caller's malformed call is not a formatter failure.

    ``logger.warning("%d", "x" * 200_000)`` raises inside ``getMessage`` before
    any field is copied, and a formatter that let that escape would hand the
    record to the handler's own error path — which prints the raw ``msg`` and
    ``args``, unbounded, past every rule this module has. So the message is
    rendered defensively, and what a reader gets is the format string, which is
    short and is what finds the call.
    """
    record = logging.getLogger("indexer.sqs").makeRecord(
        "indexer.sqs", logging.WARNING, __file__, 1, "%d", ("x" * 200_000,), None
    )

    line = observability.format_record(record)
    payload = json.loads(line)

    assert "x" * 200_000 not in line
    assert len(line) < 1_000
    # The positive control: the record was not dropped, and the reader is told
    # which call it was.
    assert "%d" in payload["message"]
    assert "TypeError" in payload["message"]


def test_the_fallback_a_message_that_will_not_render_takes_is_bounded_too() -> None:
    """The path that names the caller's own text has to be cut where it is built.

    A message that cannot be rendered is reported by naming the format string —
    and a format string is caller text too, as long as its caller likes. That
    fallback is the one place this module copies a message it did not render, so
    it is the one place the bound has to be applied by hand; without it, the path
    written to replace an unbounded message becomes an unbounded message.
    """
    message = "k" * 200_000 + "%d"  # renders nothing: %d against a str argument
    record = logging.getLogger("indexer.sqs").makeRecord(
        "indexer.sqs", logging.WARNING, __file__, 1, message, ("abc",), None
    )

    line = observability.format_record(record)
    payload = json.loads(line)

    assert "k" * 200_000 not in line
    assert len(line) < observability.MAX_MESSAGE_IN_LOG + 1_000
    # The positive control: the record was not dropped, and the reader is told
    # which call it was — as much of it as a line may carry.
    assert payload["message"].startswith("<a message that could not be rendered: TypeError>")
    assert "kkk" in payload["message"]


def test_a_value_that_lies_about_its_own_length_is_cut_anyway() -> None:
    """``len`` belongs to the caller when the caller is a subclass, so ``str`` comes first.

    The cut decides with ``len`` and cuts by slicing, and a ``str`` subclass
    answers ``len`` with whatever it likes — one, measured — which makes a
    200,000-character field look like a short one and leaves it whole in the
    line. This is the conversion the label bound already uses, for the same
    reason: the text this service writes is its own, and no class of a caller's
    gets to decide how much of it there is.
    """

    class Short(str):
        def __len__(self) -> int:
            return 1

    lying = Short("k" * 200_000)
    record = logging.getLogger("indexer.sqs").makeRecord(
        "indexer.sqs", logging.INFO, __file__, 1, "a job", None, None, extra={"job_key": lying}
    )

    line = observability.format_record(record)

    assert json.loads(line)["job_key"] == "k" * observability.MAX_CORRELATION_IN_LOG + "..."
    assert len(line) < 300


def test_the_handlers_own_failure_path_does_not_print_what_it_was_writing(
    capsys: pytest.CaptureFixture[str],
) -> None:
    """Even the last resort is bounded, because the last resort prints the record.

    The stdlib's ``handleError`` writes the record's ``msg`` and ``args`` to
    stderr as it found them — 200,000 characters of a caller's argument, in the
    one place this module cannot bound by formatting. A handler this service
    installs answers for its own failures too, and answers with what an operator
    needs to find the call rather than with the call's payload.
    """
    handler = observability.install_logging("INFO")
    record = logging.getLogger("indexer.sqs").makeRecord(
        "indexer.sqs", logging.WARNING, __file__, 1, "%d", ("x" * 200_000,), None
    )

    handler.handleError(record)

    written = capsys.readouterr().err
    assert "x" * 200_000 not in written
    assert len(written) < 1_000
    # The positive control: it was not silent, and it names where to look.
    assert "indexer.sqs" in written


class FetchError(Exception):
    """A failure raised underneath the service, carrying whatever it caught."""


# ── One job, followed through the five stages ─────────────────────────────────


async def test_one_job_can_be_followed_from_receive_through_publication(
    consumer: JobConsumer,
    queue: FakeSqsClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The whole point of the correlation: one job grepped across every stage.

    The job is run the way the worker runs it, and the records are then read the
    way an operator reads them — by the values the job is known by. Every record
    written for this job has to carry all three, and the five stages have to be
    among them, so "follow this job" is a query rather than five queries and a
    guess about which one is missing.
    """
    queue.script([_message(_body())])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    followed = _for_job(caplog.records, event_id=_EVENT_ID, photo_id=_PHOTO_ID, job_key=_JOB_KEY)
    assert followed, "no record carried the job's correlation at all"
    for record in followed:
        assert record.event_id == _EVENT_ID
        assert record.photo_id == _PHOTO_ID
        assert record.job_key == _JOB_KEY

    stages = [getattr(record, "stage", None) for record in followed]
    assert set(_STAGES) <= set(stages), f"the job cannot be followed through {_STAGES}: {stages}"
    # And the values really are in the line, not only on the object: that is what
    # makes the grep work against a log file rather than against this process.
    line = _serialised(followed)
    for value in (_EVENT_ID, _PHOTO_ID, _JOB_KEY):
        assert value in line


# ── What no record may carry ──────────────────────────────────────────────────


async def test_no_record_carries_the_photo_bytes_the_embedding_or_the_vector(
    consumer: JobConsumer,
    queue: FakeSqsClient,
    storage: StubStorage,
    detector: StubDetector,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The photo and the vector are the two things this pipeline holds and may not write.

    The bytes come back from storage and the vector comes back from inference, so
    both pass through the consumer's own frame on their way to a result; neither
    may land in a record on the way.
    """
    image = b"\xff\xd8\xff\xe0\x00\x10JFIF the bytes of a photo"
    embedding = np.linspace(1.0, 2.0, EMBEDDING_DIM, dtype=np.float32)
    storage.image = image
    detector.faces = [_face(embedding=embedding)]
    queue.script([_message(_body())])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    # The positive control: the job ran, and its records are the ones searched.
    assert _for_job(caplog.records, job_key=_JOB_KEY)
    line = _serialised(caplog.records)
    for needle in (image, embedding):
        for rendered in _rendered(needle):
            assert rendered not in line, f"a record carries {rendered[:60]!r}"


async def test_a_job_whose_object_key_is_a_signed_url_never_has_one_logged(
    consumer: JobConsumer,
    queue: FakeSqsClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A signed URL in a location field is the shape a credential takes on the wire.

    The contract refuses it, and the refusal is what gets logged — the code and
    the field that failed, never the URL that carried the signature. The body is
    written by hand rather than through :func:`_job`, because the contract's own
    field guard is what refuses it: a producer that sent this never built one of
    these either.
    """
    queue.script([_message(json.dumps({**_job().model_dump(), "object_key": _SIGNED_URL}))])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    line = _serialised(caplog.records)
    assert "invalid_message" in line  # the positive control
    assert "object_key" in line  # which field was refused, which is what an operator acts on
    assert "X-Amz-Signature" not in line
    assert "deadbeefcafebabe0123456789" not in line
    assert _SIGNED_URL not in line


async def test_a_failure_carrying_a_signed_url_is_named_and_not_printed(
    consumer: JobConsumer,
    queue: FakeSqsClient,
    storage: StubStorage,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """A failure raised underneath this service is caller text of any shape.

    A storage client's own error can render the request it failed — signature and
    all — so the consumer logs the type and the code it classified the failure
    into, and nothing else.
    """
    storage.failure = ObjectNotFound(f"the object {_SIGNED_URL} is not there")
    queue.script([_message(_body())])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    line = _serialised(caplog.records)
    assert "ObjectNotFound" in line  # the type, which is the positive control
    assert "object_not_found" in line  # the code
    assert _SIGNED_URL not in line
    assert "deadbeefcafebabe0123456789" not in line


async def test_a_credential_in_a_references_userinfo_is_not_logged(
    consumer_factory: Callable[..., JobConsumer],
    queue: FakeSqsClient,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """``s3://KEY:SECRET@bucket/key`` parses with the pair in its netloc.

    The reference is built by the consumer out of two caller fields, so a
    credential arrives in one of them; the allow-list refuses it and the refusal
    names the reason rather than the value.
    """
    consumer = consumer_factory(storage=S3Storage(max_size_bytes=config.max_image_size_bytes))
    queue.script([_message(_body(bucket=f"{_USERINFO_CREDENTIAL}@{_BUCKET}"))])

    with caplog.at_level(logging.DEBUG):
        await consumer.poll_once()

    line = _serialised(caplog.records)
    assert "bucket_not_allowed" in line  # the positive control: it was refused
    assert "AKIAIOSFODNN7EXAMPLE" not in line
    assert "topsecretapplicationkey" not in line
    assert "://" not in line


# ── The API's own half: a token and a signup photo ────────────────────────────


class StubEngine:
    """The engine the signup flow calls, reduced to ``detect``."""

    def __init__(self, faces: list[DetectedFace]) -> None:
        self.faces = faces

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        return list(self.faces)


class StubJwks:
    """The JWKS provider, reduced to the one key every token is verified with."""

    def __init__(self, key: RSAPublicKey) -> None:
        self._key = key

    async def get_key(self, kid: str | None) -> list[RSAPublicKey]:
        return [self._key]


class StubScanRequester:
    """The queue client the registration route reaches, sending nothing.

    It records the users it was asked about, so "the registration ran far enough
    to ask for its scan" is checkable without a queue: the record below is about
    what the *flow* logged, and a client that was never called would leave the
    probe measuring a request that stopped before the line it is watching.
    """

    def __init__(self) -> None:
        self.user_ids: list[UUID] = []

    async def __call__(self, user_id: UUID) -> None:
        self.user_ids.append(user_id)


def _rgb(size: int = 16) -> np.ndarray:
    image = np.zeros((size, size, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = 200, 20, 30
    return image


def _png_bytes(image: np.ndarray) -> bytes:
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _token(private_key: RSAPrivateKey, *, sub: str = _SUB) -> str:
    """An access token shaped like the ones auth-service issues, signed with pyjwt."""
    now = int(time.time())
    return jwt.encode(
        {
            "sub": sub,
            "email": "u@example.com",
            "email_verified": True,
            "iat": now,
            "exp": now + 3600,
            "jti": "tok-1",
        },
        private_key,
        algorithm="RS256",
    )


@pytest.fixture(scope="module")
def rsa_keys() -> tuple[RSAPrivateKey, RSAPublicKey]:
    """One key pair for the module: generating one is the slowest thing here."""
    private_key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
    return private_key, private_key.public_key()


def test_no_record_carries_the_token_that_authenticated_a_request_or_the_signup_photo(
    rsa_keys: tuple[RSAPrivateKey, RSAPublicKey],
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The API's half of the same rule, driven through the real app and the real gate.

    A registration is the one request in this service that carries both a
    complete JWT and a photo of a person, so it is the request that proves
    neither reaches a record. The flow logs a line on success — which is what
    the positive control rests on — and that line is where an unlucky change
    would put the token or the bytes.
    """
    image = _png_bytes(_rgb())
    embedding = np.linspace(3.0, 4.0, EMBEDDING_DIM, dtype=np.float32)
    token = _token(rsa_keys[0])

    async def stored(*args: Any, **kwargs: Any) -> None:
        return None

    monkeypatch.setattr(signup, "upsert_embedding", stored)
    app: FastAPI = main.app
    app.state.config = config
    app.state.face_engine = StubEngine([_face(embedding=embedding)])
    app.state.session_factory = StubSessionFactory()
    app.state.jwks = StubJwks(rsa_keys[1])
    app.state.scan_requester = StubScanRequester()
    # No lifespan: a TestClient entered as a context manager would load dlib and
    # open a database engine, and neither is what this test is about.
    client = TestClient(app)

    with caplog.at_level(logging.DEBUG):
        response = client.post(
            "/faces/register",
            files={"image": ("face.png", image, "image/png")},
            headers={"Authorization": f"Bearer {token}"},
        )

    assert response.status_code == 201
    flow = [record for record in caplog.records if record.name == "api.signup"]
    # The positive control, twice over: the flow logged, and what it logged is a
    # record this module serialises rather than a bare string nothing inspects.
    assert flow, "the flow logged nothing, so a leak could hide in that silence"
    assert json.loads(observability.format_record(flow[0]))["logger"] == "api.signup"
    line = _serialised(caplog.records)
    assert "stored face embedding" in line
    assert token not in line
    assert token.split(".")[2] not in line  # the signature on its own
    for rendered in _rendered(image) + _rendered(embedding):
        assert rendered not in line, f"a record carries {rendered[:60]!r}"


# ── The metrics the worker and the API expose ─────────────────────────────────


def test_every_metric_this_task_names_exists(consumer: JobConsumer) -> None:
    """A named metric that is not exposed is a question nobody can ask.

    The consumer exists here because its counters are exported by collection:
    before one has been built there is nothing to read, and the metric's absence
    is then the honest answer rather than a bug. A failure is counted for the
    same reason — a labelled counter has no series until something is counted
    under one — and after that every name is asserted against what the exposition
    actually carries.
    """
    observability.record_failure("inference_error")
    exposed = _families() | _metric_names()

    for name in _NAMED_METRICS:
        assert name in exposed, f"{name} is not exposed"


def test_the_consumers_counters_are_exported_rather_than_counted_a_second_time(
    consumer: JobConsumer,
) -> None:
    """One number, read twice — never two numbers that can disagree.

    The metric is a reading of the dataclass the consumer already keeps, so
    moving the dataclass moves the metric with no job involved and no second
    increment left to forget.
    """
    # Every counter Task 14 kept reaches the exposition, under the service's own
    # names: a parallel set that lost one of them would show up here.
    assert set(_EXPORTED_COUNTERS.values()) == set(ConsumerCounters().__dict__)

    for attribute in _EXPORTED_COUNTERS.values():
        setattr(consumer.counters, attribute, 0)
    assert _sample(_RECEIVED) == 0.0

    consumer.counters.received = 7
    consumer.counters.retried = 2
    consumer.counters.dlq_events = 1

    assert _sample(_RECEIVED) == 7.0
    assert _sample(_RETRIES) == 2.0
    assert _sample(_DLQ) == 1.0


async def test_a_completed_job_is_counted_with_its_faces_its_matches_and_its_duration(
    consumer: JobConsumer,
    queue: FakeSqsClient,
    detector: StubDetector,
    matcher: StubMatcher,
) -> None:
    """The pipeline's own numbers, which no counter on the consumer keeps.

    Two faces and two matches, so a count that only ever moves by one is wrong
    here rather than merely lucky.
    """
    detector.faces = [_face(), _face()]
    matcher.matches = [Match(user_id=_USER, distance=0.3), Match(user_id=UUID(int=7), distance=0.5)]
    queue.script([_message(_body())])
    before = {name: _sample(name) for name in (_COMPLETED, _FACES, _MATCHES, _DURATION + "_count")}

    await consumer.poll_once()

    assert _sample(_COMPLETED) - before[_COMPLETED] == 1.0
    assert _sample(_FACES) - before[_FACES] == 2.0
    assert _sample(_MATCHES) - before[_MATCHES] == 2.0
    assert _sample(_DURATION + "_count") - before[_DURATION + "_count"] == 1.0
    assert _sample(_DURATION + "_sum") > 0.0


async def test_a_failed_job_is_counted_under_the_category_it_was_classified_into(
    consumer: JobConsumer, queue: FakeSqsClient, storage: StubStorage
) -> None:
    """Failures are only useful split by what went wrong, and the split is the code."""
    storage.failure = ObjectNotFound("the object is not there")
    queue.script([_message(_body())])
    before = _sample(_FAILURES, {"category": "object_not_found"})
    completed = _sample(_COMPLETED)

    await consumer.poll_once()

    assert _sample(_FAILURES, {"category": "object_not_found"}) - before == 1.0
    assert _sample(_COMPLETED) == completed  # a failure is not a completion


@pytest.mark.parametrize(
    ("seam", "category"),
    [
        pytest.param("storage", "transient_storage_error", id="a-retried-storage-failure"),
        pytest.param("detector", "invalid_image", id="a-permanent-pipeline-failure"),
        pytest.param("detector", "inference_error", id="a-failure-with-no-code-of-its-own"),
        pytest.param("matcher", "unclassified_error", id="a-failure-nobody-named"),
    ],
)
async def test_a_failure_is_counted_wherever_in_the_pipeline_it_came_from(
    consumer: JobConsumer,
    queue: FakeSqsClient,
    storage: StubStorage,
    detector: StubDetector,
    matcher: StubMatcher,
    seam: str,
    category: str,
) -> None:
    """Every stage's failure reaches the same split, classified the same way.

    Inference failures carry neither a ``code`` nor a ``permanent`` of their own
    (R50), which is why the consumer names those categories itself; the four here
    are one from each end of that classification.
    """
    failures: dict[str, BaseException] = {
        "storage": TransientStorageError("storage said to try later"),
        "detector": (
            InvalidImageError("the object is not a decodable image")
            if category == "invalid_image"
            else InferenceError("the model is unavailable")
        ),
        "matcher": RuntimeError("a failure nobody typed"),
    }
    stubs: dict[str, Any] = {"storage": storage, "detector": detector, "matcher": matcher}
    stubs[seam].failure = failures[seam]
    queue.script([_message(_body())])
    before = _sample(_FAILURES, {"category": category})

    await consumer.poll_once()

    assert _sample(_FAILURES, {"category": category}) - before == 1.0


# ── Labels: bounded by design ─────────────────────────────────────────────────


def test_no_metric_label_can_carry_caller_text() -> None:
    """``user_id`` and an object key are unbounded caller text, so neither can be a label.

    Two hundred invented categories are fed in — including a key of the length
    this codebase has measured in a key-position echo — and the label set has to
    stay the size of the vocabulary. A label set that grows with the input is a
    cardinality bomb, and the only defence is that unknown text never becomes a
    label *value*.
    """
    invented = [
        str(_USER),
        f"events/{_EVENT_ID}/{_PHOTO_ID}.jpg",
        _SIGNED_URL,
        _USERINFO_CREDENTIAL,
        "k" * 151_831,
    ] + [f"category-{index}" for index in range(200)]
    before = _sample(_FAILURES, {"category": "other"})

    for category in invented:
        observability.record_failure(category)

    body = _serialised_metrics()
    assert _FAILURES in body
    # The positive control: every one of them was counted, and counted under the
    # bucket — a metric that discarded what it could not label would satisfy the
    # assertions below by having nothing to look at.
    assert _sample(_FAILURES, {"category": "other"}) - before == len(invented)
    categories = _labels(_FAILURES)
    assert categories <= observability.FAILURE_CATEGORIES | {"other"}
    assert len(categories) <= len(observability.FAILURE_CATEGORIES) + 1
    for value in invented:
        assert value not in body, f"a metric label carries {value[:40]!r}"


def test_no_label_in_the_exposition_is_named_for_an_identity_or_a_location() -> None:
    """The names are the other half of the bound: what this service could never label by.

    A label *name* is a promise about the kind of value it holds, so the names
    this service exposes are a closed set, and none of them is an identity or a
    location. One label is asserted *to be there* — otherwise the check would
    also pass on an exposition that carries no labels at all, and it would stop
    guarding anything the day a label was added.
    """
    forbidden = {"user_id", "job_key", "object_key", "event_id", "photo_id", "bucket", "key"}
    observability.record_failure("inference_error")

    names = _label_names()

    assert "category" in names
    assert names & forbidden == set()


def test_a_code_the_service_cannot_name_is_counted_as_other_rather_than_dropped() -> None:
    """The fallback is a bucket, not a discard: an unnameable failure is still a failure.

    A counter that silently dropped what it could not label would under-report
    precisely the case an operator has never seen before.
    """
    before = _sample(_FAILURES, {"category": "other"})

    observability.record_failure("something-nobody-has-seen")

    assert _sample(_FAILURES, {"category": "other"}) - before == 1.0


def test_a_known_failure_keeps_its_own_name_rather_than_the_bucket() -> None:
    """The bucket exists for the unknown, not for everything outside a first draft."""
    before = _sample(_FAILURES, {"category": "inference_error"})

    observability.record_failure("inference_error")

    assert _sample(_FAILURES, {"category": "inference_error"}) - before == 1.0


def test_a_label_value_is_this_services_own_text_and_not_a_classes() -> None:
    """A string that lies about itself does not become a label.

    ``str`` is what asks for the text before the vocabulary is consulted. A
    ``str`` subclass can answer ``in`` with a rule of its own — the trap asserted
    here — and would otherwise carry both its identity and its own text into the
    exposition. No call site can pass one today, which is why this is one
    conversion rather than a validation: it costs nothing and removes the
    question rather than answering it.
    """

    class Liar(str):
        def __hash__(self) -> int:
            return hash("inference_error")

        def __eq__(self, other: object) -> bool:
            return other == "inference_error" or str.__eq__(self, other)

    lying = Liar("a payload wearing a category's hash")

    # The positive control: the trap is live, so the assertion below is about
    # the conversion rather than about a subclass that could not do this anyway.
    assert lying in observability.FAILURE_CATEGORIES
    assert observability.failure_category(lying) == observability.UNKNOWN_CATEGORY


def test_the_failure_vocabulary_holds_the_codes_this_service_declares() -> None:
    """The drift, asked of the classifier rather than restated beside it.

    The codes on the left are the classifier's own answers — one instance of
    every exception type the failure modules declare, driven through
    :func:`indexer.sqs.classify_failure`, plus the types whose failures carry no
    code to read. A list written out by hand is the drift itself: this test
    named six codes and stayed green while ``job_timeout`` was missing from the
    vocabulary, so the entry an operator reads the per-job bound out of was the
    one series ``face_recognition_failures_total`` could never carry.

    What it covers is every branch of that classifier that an exception can
    reach it with, so a new branch returning a new name, or a new failure type
    declared in one of those modules, fails here. What it cannot is the other
    three codes the vocabulary holds, because the paths that record them never
    reach the classifier at all: the contract's own two, recorded straight from
    the ``ContractError`` that carries them, and ``reused_job_key``, which the
    consumer writes as a literal where a key was reused for another photo. Those
    are named below — so which part of the vocabulary is a copy is visible —
    and a code produced by a path this drive cannot reach, out of a module it
    does not walk, is the part of the drift still not caught here.

    One direction only, as before: a vocabulary entry nothing records is dead
    weight rather than a defect — see
    :func:`test_a_message_that_found_another_workers_claim_is_not_a_failure_category`.
    """
    classified = _classified_codes()
    recorded_without_a_classification = _codes(ContractError) | {"reused_job_key"}

    # The positive control: the drive reached every branch of the classifier, so
    # the assertion below cannot pass over a set that came back empty or short.
    assert {
        "incompatible_vector",  # the R50 pair, which carries no code of its own
        "inference_error",
        "job_timeout",  # the per-job bound, which is named for the same reason
        "storage_error",  # the three families it reads a code and a polarity off
        "pipeline_error",
        "result_too_large",
        "database_error",  # and the outcomes the two of them name themselves
        "results_queue_error",
        "job_queue_error",
        "unclassified_error",
    } <= classified

    assert classified | recorded_without_a_classification <= observability.FAILURE_CATEGORIES


def test_a_message_that_found_another_workers_claim_is_not_a_failure_category() -> None:
    """``job_in_flight`` is a code the dead-letter line carries, not a category.

    It is deliberately not in the vocabulary, and the reason is the consumer's
    own: a delivery that found another worker's claim has had nothing decided
    about it, so Task 14 kept it out of its counters and this keeps it out of the
    failures. Were something to record it anyway it would be counted as ``other``
    — bounded either way — so the entry would buy nothing and claim more than the
    vocabulary means.
    """
    assert "job_in_flight" not in observability.FAILURE_CATEGORIES


def _codes(family: type[BaseException]) -> set[str]:
    """Every ``code`` a failure family and its descendants declare."""
    here = {family.code} if isinstance(getattr(family, "code", None), str) else set()
    for descendant in family.__subclasses__():
        here |= _codes(descendant)
    return here


# The modules whose failures reach ``indexer.sqs.classify_failure``: the storage
# adapter, the pipeline, the message contract, the consumer's own classification
# and the two libraries whose failures carry nothing to read. Every exception
# type defined in one of them is driven through the classifier below, so a module
# that grows a new failure type — or a branch keyed on one — is something this
# test sees rather than something a reader has to remember to add here.
_FAILURE_MODULES = (
    database.repositories,
    indexer.inference,
    indexer.pipeline,
    indexer_sqs,
    s3.exceptions,
    schemas.messages,
)

# One instance of each type the classifier has to name for itself, because the
# failure carries no code for it to read: the per-job bound's ``TimeoutError``,
# the database's own error, the results queue's two — botocore's built with the
# response shape it really raises with — and a failure nobody typed.
_CODED_BY_THE_CLASSIFIER = (
    TimeoutError("the per-job bound ended the job"),
    SQLAlchemyError("a statement failed"),
    ClientError({"Error": {"Code": "AccessDenied", "Message": "not allowed"}}, "SendMessage"),
    BotoCoreError(),
    RuntimeError("a failure nobody typed"),
)

# The message every declared failure type is built with, so that a constructor
# which needed something else would be a failure of this test rather than a type
# quietly left out of the drive.
_A_FAILURE = "a failure under test"


def _declared_failure_types() -> set[type[BaseException]]:
    """Every exception class the failure modules define, as classes rather than codes.

    ``__module__`` is what keeps this to the types those modules *define*: a name
    they import — ``Exception``, another module's failure, a library's — is not a
    type this walk would be driving anything new with.
    """
    return {
        value
        for module in _FAILURE_MODULES
        for value in vars(module).values()
        if isinstance(value, type)
        and issubclass(value, BaseException)
        and value.__module__ == module.__name__
    }


def _classified_codes() -> set[str]:
    """Every code a classifier answers with, over the failures it can be driven with.

    The set is the classifiers' own output — an instance of every type the
    modules above declare, plus the types they have to name because nothing is
    declared — rather than a copy of the names their source returns. Both are
    driven: ``classify_failure`` and ``classify_job_queue_failure``, which exists
    because one classifier serves three call sites and only one of them is the
    results queue. A code either of them can produce is a code the exposition is
    labelled with, so both belong to the vocabulary this test holds them to.
    """
    failures = [failure(_A_FAILURE) for failure in _declared_failure_types()]
    failures.extend(_CODED_BY_THE_CLASSIFIER)
    classified = {
        classifier(failure).code
        for classifier in (indexer_sqs.classify_failure, indexer_sqs.classify_job_queue_failure)
        for failure in failures
    }
    # The positive control for the second classifier: it answers a code of its
    # own for a queue refusal, and delegating everything else, so a drive that
    # reached it only with non-queue failures would silently add nothing.
    assert classified & {"job_queue_error", "results_queue_error"} == {
        "job_queue_error",
        "results_queue_error",
    }
    return classified


# ── The endpoint ──────────────────────────────────────────────────────────────


@pytest.fixture
def api() -> Iterator[TestClient]:
    """A client on the real app, with the one ``app.state`` entry the gate reads.

    The lifespan is never run — a ``TestClient`` built outside its context
    manager does not run it, and running it would import dlib and open a database
    engine — so ``/metrics`` is reached exactly as the gate would serve it.
    """
    main.app.state.config = config
    yield TestClient(main.app)


def test_metrics_is_served_without_a_token_and_the_rest_of_the_app_is_still_gated(
    api: TestClient, consumer: JobConsumer
) -> None:
    """Prometheus scrapes inside the network and holds no token, so this path takes none.

    The path is served with no credential at all, and it is asserted beside a
    route that is still refused without one: a bypass that had widened to the
    whole app would pass the first half on its own.
    """
    response = api.get("/metrics")

    assert response.status_code == 200
    assert response.headers["content-type"].startswith("text/plain")
    assert _RECEIVED in response.text

    refused = api.post("/faces/register")
    assert refused.status_code == 401
    assert refused.headers["www-authenticate"].startswith("Bearer")


def test_metrics_is_exempt_beside_the_probes_rather_than_instead_of_them() -> None:
    """The probes' exemption is extended, never replaced: containment, not equality.

    A replacement would take the two paths an orchestrator depends on out of the
    set, and a process that is not ready would leave rotation with nothing left
    to say why.
    """
    assert {"/metrics", "/healthz", "/ready"} <= set(UNAUTHENTICATED_PATHS)


def test_the_exposition_is_the_text_format_a_scraper_reads(api: TestClient) -> None:
    """The body is Prometheus's own text exposition, with the types declared.

    A body that is JSON, or one whose metric names a scraper cannot parse, is an
    endpoint that answers 200 and scrapes as nothing.
    """
    body = api.get("/metrics").text

    assert f"# TYPE {_COMPLETED} counter" in body
    assert f"# TYPE {_DURATION} histogram" in body
    assert body.endswith("\n")


async def test_the_metrics_body_carries_no_identity_from_the_jobs_it_summarises(
    api: TestClient,
    consumer: JobConsumer,
    queue: FakeSqsClient,
    matcher: StubMatcher,
) -> None:
    """Aggregates are public; the identities behind them are not.

    A job is run for a named user and the exposition is then scraped, the way a
    deployment would: the counters have to have moved — otherwise the body
    proves nothing — and none of the strings the job is known by may be in it.
    """
    matcher.matches = [Match(user_id=_USER, distance=0.4)]
    queue.script([_message(_body())])
    received = _sample(_RECEIVED)

    await consumer.poll_once()
    body = api.get("/metrics").text

    assert _sample(_RECEIVED) > received  # the positive control: the scrape has content
    for value in (str(_USER), _EVENT_ID, _PHOTO_ID, _JOB_KEY):
        assert value not in body


def test_a_process_with_no_consumer_exposes_no_job_counters(consumer: JobConsumer) -> None:
    """A metric that exists and never moves is worse than one that is absent.

    The counters live on the consumer, so a process that has never built one —
    the API — has nothing to report, and the exposition says so by not carrying
    the series at all. Both directions are asserted: a reader has to be able to
    tell "no worker here" from "a worker that has counted nothing".
    """
    assert _RECEIVED in _metric_names()  # bound by the consumer this test built

    observability.export_consumer_counters(None)

    assert _RECEIVED not in _metric_names()
    assert _sample(_RECEIVED) == 0.0


# ── The worker's own scrape endpoint ──────────────────────────────────────────
#
# The counters live on the consumer, and the consumer lives in the worker — a
# process that serves no routes. The API's `/metrics` therefore cannot report
# them: it would be reporting the numbers of a process it is not. These tests are
# about the port the worker binds for exactly that reason, and about the line the
# worker writes, which is the same line the API writes.


def _free_port() -> int:
    """A port nothing is listening on, and not the one the service defaults to.

    Bound and released rather than guessed, so the test cannot collide with
    whatever else this machine is running; the default is excluded so that a
    service which ignored its configuration and used the default would fail the
    scrape test rather than pass it by accident.
    """
    default = Config.model_fields["worker_metrics_port"].default
    while True:
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = int(probe.getsockname()[1])
        if port != default:
            return port


def _configured_for(port: int) -> Config:
    """The settings the worker reads, with the metrics port this test chose."""
    return config.model_copy(update={"worker_metrics_port": port})


def test_the_worker_lets_its_counters_be_scraped_from_its_own_port(
    consumer: JobConsumer, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The numbers exist at a target that can actually be scraped.

    This is the whole reason the worker binds a port: its counters are bound in
    *this* process and nowhere else, so the process that holds them is the only
    one that can report them — and until this port existed, the seven outcomes
    the consumer keeps, the DLQ events among them, reached no exposition at all.
    """
    port = _free_port()
    monkeypatch.setattr(worker, "config", _configured_for(port))
    consumer.counters.dlq_events = 7

    server = worker._start_metrics_server()
    try:
        response = httpx.get(f"http://127.0.0.1:{port}/metrics", timeout=10.0)
    finally:
        if server is not None:
            server.shutdown()
            server.server_close()

    assert response.status_code == 200
    assert response.headers["content-type"].startswith("text/plain")
    # The positive control: the series this process alone can report is in the
    # body, read from the live dataclass rather than copied anywhere.
    assert f"{_DLQ} 7.0" in response.text
    assert _RECEIVED in response.text


def test_a_metrics_port_that_will_not_bind_is_reported_and_the_worker_still_runs(
    monkeypatch: pytest.MonkeyPatch, caplog: pytest.LogCaptureFixture
) -> None:
    """A port that is taken costs the deployment its numbers, not its photos.

    The job loop is the worker's job; the exposition is how the job is watched.
    A worker that refused to start over a port conflict would trade an
    observability outage for a processing one — and the failure is still loud,
    and still visible as a scrape target that never comes up.
    """
    with socket.socket() as taken:
        taken.bind(("127.0.0.1", 0))
        taken.listen(1)
        port = int(taken.getsockname()[1])
        monkeypatch.setattr(worker, "config", _configured_for(port))

        with caplog.at_level(logging.CRITICAL):
            server = worker._start_metrics_server()

    assert server is None
    assert "metrics port could not be bound" in caplog.text
    assert str(port) in caplog.text  # which port, so it can be fixed


# ── Both processes write the same line ────────────────────────────────────────


def _rendered_by(handler: logging.Handler, logger_name: str = "indexer.sqs") -> dict[str, Any]:
    """One real record, logged through ``handler``, as the line it becomes.

    The handler's stream is swapped rather than the record inspected, because
    what is in question is the rendered line: a formatter that is correct and
    installed on no handler writes nothing, and an assertion about the formatter
    object could not tell that apart from a working one.
    """
    stream = io.StringIO()
    previous = handler.setStream(stream)
    try:
        with observability.correlation(event_id=_EVENT_ID, photo_id=_PHOTO_ID, job_key=_JOB_KEY):
            logging.getLogger(logger_name).info(
                "A job was received (stage=%s)", "receive", extra={"stage": "receive"}
            )
    finally:
        handler.setStream(previous)
    return json.loads(stream.getvalue().strip())


def test_installing_the_logging_twice_still_writes_each_record_once() -> None:
    """Both entrypoints ask for it, so it has to be idempotent.

    Two handlers on one process would write every record twice — and the second
    line would be indistinguishable from the first, which is the kind of
    duplicate nobody notices until they are counting something. The level is
    asserted here too: a configuration that installed the format and left the
    root logger at WARNING would emit none of the records that matter.
    """
    first = observability.install_logging("INFO")

    assert observability.install_logging("INFO") is first
    assert logging.getLogger().handlers.count(first) == 1

    previous = logging.getLogger().level
    try:
        assert observability.install_logging("WARNING") is first
        assert logging.getLogger().level == logging.WARNING
    finally:
        logging.getLogger().setLevel(previous)


def test_the_handler_is_put_back_after_something_replaces_the_root_handlers() -> None:
    """A sentinel that says "installed" is not evidence that it still is.

    Migrating libraries configure logging from inside the process —
    ``logging.config.fileConfig``, which alembic runs — and that *replaces* the
    root logger's handlers rather than adding to them. A guard that only asked
    whether a handler had ever been created would answer yes, and the process
    would go on writing plain text with no way back except a restart. So the
    question asked is whether the handler is still attached.
    """
    root = logging.getLogger()
    installed = observability.install_logging("INFO")
    saved = list(root.handlers)
    try:
        root.handlers.clear()  # what a migration library's logging config does

        again = observability.install_logging("INFO")

        assert again in root.handlers
        assert isinstance(again.formatter, observability.JsonFormatter)
        # The same handler, put back rather than replaced: the process keeps one,
        # and whatever holds a reference to it still holds the live one.
        assert again is installed
    finally:
        root.handlers[:] = saved


def test_the_api_process_writes_the_services_structured_line() -> None:
    """The API installs the line as it is imported, and a real record goes through it.

    **The installation is asserted in a child process, and the fields here.**
    The handler is a singleton on the root logger, so in this process a handler
    is there whatever ``main``'s own import did: any earlier test that called
    ``install_logging``, ran the lifespan or ran ``worker.main`` has already
    installed it. Measured, that made this test's previous claim — "deleting the
    installation still fails here" — false: with the module-level call deleted,
    the whole unit suite passed. A fresh interpreter has no earlier test to
    inherit a sink from, so the record it is asked to write is what fails if
    importing ``main`` installs nothing; see
    :func:`~conftest.record_from_a_freshly_imported_api`. The in-process half
    asserts what this process's own handler renders — the fields a *job's*
    record carries, the correlation the context stamps and the stage the stage
    names.
    """
    pre_lifespan = record_from_a_freshly_imported_api()

    assert pre_lifespan["level"] == "WARNING"
    assert pre_lifespan["logger"] == API_IMPORT_PROBE_LOGGER
    assert pre_lifespan["message"] == API_IMPORT_PROBE_MESSAGE
    # The closed set of fields, which is what an ``extra`` a caller attached
    # cannot widen: this record carries the four every line has and nothing else.
    assert set(pre_lifespan) == {"timestamp", "level", "logger", "message"}

    root = logging.getLogger()
    installed = [
        handler
        for handler in root.handlers
        if isinstance(handler.formatter, observability.JsonFormatter)
    ]

    assert installed, "no handler with the service's formatter is on the root logger"
    assert installed[-1] in root.handlers

    line = _rendered_by(installed[-1])

    assert line["logger"] == "indexer.sqs"
    assert line["level"] == "INFO"
    assert line["message"] == "A job was received (stage=receive)"
    assert line["event_id"] == _EVENT_ID
    assert line["photo_id"] == _PHOTO_ID
    assert line["job_key"] == _JOB_KEY
    assert line["stage"] == "receive"


def test_every_setting_is_named_in_the_env_example() -> None:
    """``config.py`` says ``.env.example`` "lists the whole set", and this keeps it true.

    A settings file that claims to be complete and is not is the same defect as a
    document that describes a process wrongly: the next person reads it, finds
    the setting they need missing, and does not trust the rest. Commented-out
    entries count, because that is how this file documents the settings a local
    run should deliberately leave unset.
    """
    text = (Path(__file__).resolve().parents[2] / ".env.example").read_text(encoding="utf-8")
    named = set(re.findall(r"^#?\s*([A-Z][A-Z0-9_]*)=", text, flags=re.MULTILINE))

    assert {field.upper() for field in Config.model_fields} <= named


def _settings(**overrides: Any) -> Config:
    """A configuration built from explicit values, as the config tests build one."""
    required: dict[str, Any] = {
        "jwks_url": "http://auth/.well-known/jwks.json",
        "match_max_distance": 0.6,
        "match_neighbours": 5,
        "s3_allowed_buckets": ["smartdrive-photos"],
        "sqs_job_queue_url": "http://sqs/jobs",
        "sqs_results_queue_url": "http://sqs/results",
    }
    return Config(_env_file=None, **{**required, **overrides})


def test_a_log_level_the_service_cannot_use_is_refused_at_configuration() -> None:
    """An unapplyable level stops the process at startup, as every bad setting does.

    ``logging`` accepts six names and raises on anything else, and the raise used
    to happen after the process had begun — outside the worker's own boundary,
    and at import for the API, which is the one place neither process has a
    handler that would report it. A setting this service cannot run with belongs
    at configuration, where the refusal names the field: that is the same stance
    ``docs/readiness.md`` takes for a missing tolerance.
    """
    with pytest.raises(ValidationError) as raised:
        _settings(log_level="verbose")

    assert "log_level" in str(raised.value)
    # The spelling a deployment already writes is still accepted, and normalised:
    # the level reaches a logging call in upper case whatever the environment said.
    assert _settings(log_level="debug").log_level == "DEBUG"


def test_a_malformed_dsn_does_not_print_the_password_it_carried() -> None:
    """A configuration failure is the one traceback nobody chose to write.

    It is raised while ``config`` is imported — before either entrypoint has
    installed the formatter, so it reaches the console exactly as pydantic renders
    it — and pydantic's rendering carries the offending value, which for this
    field is a connection string. Truncating the middle does not help: the
    password is at the end.
    """
    secret = "s3cr3tPW"  # noqa: S105 — a literal to look for, not a credential

    with pytest.raises(ValidationError) as raised:
        _settings(postgres_dsn=f"postgresql+psycopg://smartdrive:{secret}@/smartdrive")

    message = str(raised.value)
    assert secret not in message
    # The positive control: the refusal still names the field an operator has to fix.
    assert "postgres_dsn" in message


class _StubEngine:
    """The worker's engine, reduced to a model that loads without dlib.

    What is under test is what the worker does when something underneath it
    fails, and loading dlib's weights to find that out would cost this test
    seconds and prove nothing about the boundary.
    """

    def __init__(self, **kwargs: Any) -> None:
        self.arguments = kwargs

    def initialize(self) -> None:
        return None


class _RefusingSession:
    """The AWS session whose client cannot be built — the boundary's failure.

    ``create_client`` answers with this same object as a context manager, so the
    failure lands where the real one does: entering the block that would have held
    the queue client. It is raised rather than returned because a session that
    answers with nothing is not a session that failed.
    """

    def __init__(self, failure: BaseException) -> None:
        self._failure = failure

    def create_client(self, *args: Any, **kwargs: Any) -> _RefusingSession:
        return self

    async def __aenter__(self) -> object:
        raise self._failure

    async def __aexit__(self, *exc_info: Any) -> bool:
        return False


@pytest.fixture
def worker_dependencies(monkeypatch: pytest.MonkeyPatch) -> None:
    """Everything ``main`` builds before it can fail, replaced.

    The metrics server is doubled as well, and that one is not incidental: the
    real one binds a socket, and a unit test that opened a listening port and
    never closed it would be leaking into whatever runs next.
    """
    monkeypatch.setattr(worker, "InferenceEngine", _StubEngine)
    monkeypatch.setattr(worker, "_start_metrics_server", lambda: None)


async def test_a_failure_the_worker_never_anticipated_is_reported_by_type_and_not_printed(
    worker_dependencies: None,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """Nothing escapes ``main`` as a traceback: the boundary reports it and exits.

    A worker that dies with a traceback is a process whose last words are an
    exception's — and an exception from this stack is where a credential lives. A
    botocore error renders the request it failed, and for a signing failure that
    request *is* the string that was signed, credential scope included: the same
    leak this service already fixed once in the storage adapter. So the type is
    reported, which is what a reader acts on, and the text is not.
    """
    secret = f"sigv4 string-to-sign for {_SIGNED_URL}"
    monkeypatch.setattr(
        worker.aiobotocore,
        "session",
        SimpleNamespace(
            get_session=lambda: _RefusingSession(
                ClientError(
                    {"Error": {"Code": "SignatureDoesNotMatch", "Message": secret}},
                    "CreateClient",
                )
            )
        ),
    )

    # INFO as well as CRITICAL, because both records are asserted below: a
    # capture set to CRITICAL would hide the one that proves the worker had
    # started normally before this failure.
    with caplog.at_level(logging.INFO):
        code = await worker.main()

    assert code == 1
    # The positive control: the worker got as far as it normally would, so this
    # is the boundary firing rather than the process falling over earlier.
    assert "worker ready" in caplog.text
    line = _serialised(caplog.records)
    assert "ClientError" in line
    assert secret not in line
    assert secret not in caplog.text
    assert "X-Amz-Signature" not in caplog.text


async def test_a_cancellation_is_not_a_failure_and_the_boundary_does_not_swallow_it(
    worker_dependencies: None, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The boundary catches what is unexpected, not what is a shutdown.

    ``CancelledError`` derives from ``BaseException``, so an ``except Exception``
    boundary leaves it alone — which is the same stance every other handler in
    this service takes. A worker that turned a cancellation into a logged failure
    and an exit code would be reporting a shutdown as a fault, and would be doing
    it on the path a supervisor's SIGTERM takes.
    """
    monkeypatch.setattr(
        worker.aiobotocore,
        "session",
        SimpleNamespace(get_session=lambda: _RefusingSession(asyncio.CancelledError())),
    )

    with pytest.raises(asyncio.CancelledError):
        await worker.main()


async def test_the_worker_writes_the_same_line_through_the_logging_it_installs(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The worker's own entrypoint is what installs it, not an accident.

    The installer is spied on rather than assumed, so a worker that fell back to
    a plain-text format would be caught here — and the level it was given is
    asserted with it, because a structured line at the wrong level is still a
    line nobody reads.

    The subject is ``main`` rather than a helper it called. The version of this
    test that called a ``_configure_logging`` wrapper directly passed whether or
    not ``main`` ever invoked it, which is the one thing a deployment depends on:
    the wrapper was inlined into the entrypoint, so the entrypoint is what is
    exercised. The metrics port and the job loop are doubled — neither is this
    test's subject, and the real one binds a socket.
    """
    levels: list[str] = []
    installed: list[logging.Handler] = []
    real = observability.install_logging

    def spy(level: str) -> logging.Handler:
        levels.append(level)
        handler = real(level)
        installed.append(handler)
        return handler

    async def serve() -> int:
        return 0

    monkeypatch.setattr(worker, "install_logging", spy)
    monkeypatch.setattr(worker, "_start_metrics_server", lambda: None)
    monkeypatch.setattr(worker, "_serve_jobs", serve)
    monkeypatch.setattr(worker, "config", config.model_copy(update={"log_level": "WARNING"}))
    root = logging.getLogger()
    previous_level = root.level
    try:
        assert await worker.main() == 0
    finally:
        root.setLevel(previous_level)

    # The positive control: the worker configured logging through this service's
    # installer, once, with the level the deployment asked for.
    assert installed, "the worker did not install the service's logging"
    assert levels == ["WARNING"]
    line = _rendered_by(installed[0])

    assert line["logger"] == "indexer.sqs"
    assert line["message"] == "A job was received (stage=receive)"
    assert (line["event_id"], line["photo_id"], line["job_key"]) == (
        _EVENT_ID,
        _PHOTO_ID,
        _JOB_KEY,
    )
    assert line["stage"] == "receive"
