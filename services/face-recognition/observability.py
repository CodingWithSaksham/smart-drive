"""What this service writes down about a job: its records, and the numbers read off them.

Two cross-cutting concerns live here because they are the same concern twice.
A **record** says what happened, and the one thing that makes a record useful
during an incident is that it can be tied to the job it is about — so the three
values a job is known by (``event_id``, ``photo_id``, ``job_key``) are stamped on
every record written while that job is in flight, rather than passed to each of
the dozen places that write one. A **metric** says how often, and the one thing
that makes a metric safe is that its labels cannot grow with its input.

**The stamping is bounded and the serialisation is closed, and both are
deliberate.** ``job_key`` is caller text and the contract puts no bound on it, so
:func:`correlation` cuts every value where it is stamped: a key cannot make every
record about its job 151,831 characters long. The bound is
:data:`MAX_CORRELATION_IN_LOG`, and it is the same one ``indexer.sqs`` applies
when it interpolates a key into a message. :func:`format_record` then writes a
closed set of fields — the level, the logger, the message, the correlation and
the stage — and nothing else: an ``extra`` a caller attached is not rendered, and
an exception is named by its type rather than printed, because an exception's own
text is where a credential, a host name or a signed URL lives. The message itself
is cut at :data:`MAX_MESSAGE_IN_LOG` on every path it can take — the one that
renders and the fallback a call that cannot render leaves — which is the last
place a body-sized string can still be stopped.

**Nothing here is installed by hand.** The record factory is set when this module
is imported, so a process gets it by importing anything that logs about a job —
the consumer, the API — and a new entrypoint cannot forget to. The JSON
serialisation is the other half and is installed by whoever configures logging
(``JsonFormatter``); the messages carry the correlation as well, so a plain-text
handler is still greppable for one job across all five stages.

**The consumer's counters are exported, not counted twice.** An earlier task kept
seven counters on ``JobConsumer`` — received, published, duplicates, retried,
refused, reused keys, DLQ events — and wrote down that they are what an operator
watches until this module exports them. :class:`_ConsumerCountersCollector` reads
that dataclass when the registry is scraped, so the number in the exposition and
the number on the consumer cannot disagree: there is only one of each. What this
module counts for itself is what no counter kept — a completed job's duration,
the faces it found, the matches it made, and the category of each failure.

Queue lag is deliberately not among them. Real SQS publishes
``ApproximateAgeOfOldestMessage`` on the queue itself, continuously and whether
or not a worker is running, so a gauge computed here could only be a worse copy
of a number the platform already exports — one that reads zero while this worker
is idle and a stranger's backlog is ageing, and that a scrape has to reach this
process to see at all. The deployment alarms on the queue's own attribute.

One caveat, measured rather than assumed: LocalStack 3.0 — the stack the test
compose runs — does not implement that attribute and refuses the name, so this
is a statement about the deployment's queue, not about every SQS-shaped
endpoint. Nothing in this service reads it.

**A metric label is bounded by construction, not by hope.** ``user_id`` and
``object_key`` are exactly the kind of value Prometheus labels must never take,
and they are not labels here: the only label this service defines is ``category``,
and its values come from :data:`FAILURE_CATEGORIES`, a closed vocabulary of the
codes this service's own failure types declare. A code outside it is counted as
``other`` — a bucket, never a new label value — so a producer inventing a
thousand failure codes cannot widen the label set.
"""

from __future__ import annotations

import contextlib
import json
import logging
import sys
from contextvars import ContextVar
from datetime import UTC, datetime
from typing import TYPE_CHECKING, Any, Final

from prometheus_client import (
    CONTENT_TYPE_LATEST,
    REGISTRY,
    Counter,
    Histogram,
    generate_latest,
)
from prometheus_client.core import CounterMetricFamily

if TYPE_CHECKING:
    from collections.abc import Iterator, Mapping

    from indexer.sqs import ConsumerCounters

# How much caller text a log line may repeat. A correlation value is repeated on
# every record written about its job, so this is the multiple that decides how
# long an incident's log is: a `job_key` with no bound of its own — the contract
# leaves it to the producer — must not turn one record into a body. The consumer
# applies the same number when it interpolates a key into a message, from here,
# so the two cannot drift.
MAX_CORRELATION_IN_LOG: Final = 128

# How long the message of one record may be. Modules cut what they interpolate;
# this is the backstop for what they did not, because a formatter is the last
# place a string can be stopped before it becomes a line in someone's log store.
MAX_MESSAGE_IN_LOG: Final = 4096

# The three values a job may be correlated by, and the whole of the vocabulary:
# a user id is an identity and an object key is a location, and neither is what
# makes a record findable. `correlation` is keyword-only for the same reason —
# the names exist here and nowhere else.
_CORRELATION_FIELDS: Final = ("event_id", "photo_id", "job_key")

# The stage a record belongs to, as it is stamped on the record. Five names, one
# per stage of the pipeline, so "follow this job" is a query over a closed set.
STAGE_FIELD: Final = "stage"

# What a failure may be counted as. Every code is declared by a failure type in
# this service — the storage family, the pipeline family, the message contract —
# or named by the consumer where the failure that raised it declares nothing: the
# database's and the results queue's own errors, R50's two, the per-job bound's
# `job_timeout`, and the outcome given to what it cannot recognise at all. A code
# outside this set is not a label value: it is counted as `other`, which is what
# keeps the label set the size of this list.
FAILURE_CATEGORIES: Final[frozenset[str]] = frozenset(
    {
        # s3.storage
        "storage_error",
        "object_not_found",
        "access_denied",
        "bucket_not_allowed",
        "object_too_large",
        "invalid_reference",
        "transient_storage_error",
        # indexer.pipeline
        "pipeline_error",
        "invalid_image",
        "unknown_image_size",
        "image_too_many_pixels",
        "invalid_embedding",
        "decoder_out_of_memory",
        # schemas.messages
        "invalid_message",
        "unknown_schema_version",
        # indexer.sqs: the failures it classifies rather than receives
        "result_too_large",
        "incompatible_vector",
        "inference_error",
        "job_timeout",
        "database_error",
        "results_queue_error",
        "job_queue_error",
        "unclassified_error",
        "reused_job_key",
    }
)
# `job_in_flight` is deliberately not here even though the consumer names it: it
# is the code a delivery that found another worker's claim carries to the
# dead-letter line, and nothing about that job has been decided — the same reason
# Task 14 kept it out of its counters. Were something to record it, it would be
# counted as `other`, so the entry would buy nothing and would make this
# vocabulary claim more than it means. `job_timeout` reads like it and is the
# opposite case: the bound is what ended the job, `classify_failure` gives it
# that name precisely so an operator can tell the bound apart from an
# unclassified failure, and `record_failure` is handed the name it gives — so
# leaving it out would make the one series that reading rests on a series that
# can never move.

# The category an unrecognised code is counted under. Named so that a reader can
# tell "this deployment has never seen this" from a category that is missing.
UNKNOWN_CATEGORY: Final = "other"

# The media type the exposition is served with, kept here so the endpoint does
# not import Prometheus's client itself.
METRICS_CONTENT_TYPE: Final = CONTENT_TYPE_LATEST

_PREFIX: Final = "face_recognition"

# ── Correlation: the three values a job is known by, on every record ──────────

_EMPTY: Final[Mapping[str, str]] = {}

# Per task, not per process: the consumer handles the messages of one batch
# concurrently, so the context a job sets must not be visible to its siblings.
# `asyncio.to_thread` copies it into the thread inference runs on, which is what
# keeps the dlib stage's records followable.
_CORRELATION: ContextVar[Mapping[str, str]] = ContextVar(
    "face_recognition_correlation", default=_EMPTY
)

_BASE_RECORD_FACTORY = logging.getLogRecordFactory()


def bounded(value: str) -> str:
    """``value``, cut at :data:`MAX_CORRELATION_IN_LOG` and marked when it was cut.

    ``str`` first, because the measurement and the cut would otherwise be the
    caller's: a ``str`` subclass answers ``len`` with whatever it likes — one,
    measured — and a 200,000-character field would look short and stay whole.
    The conversion is what makes the text this service's own, which is the same
    thing :func:`failure_category` does to a label value and for the same reason.
    """
    text = str(value)
    if len(text) <= MAX_CORRELATION_IN_LOG:
        return text
    return f"{text[:MAX_CORRELATION_IN_LOG]}..."


def _stamped(*args: Any, **kwargs: Any) -> logging.LogRecord:
    """The record factory: whatever the context holds is put on the record.

    Set once, at import, so that a record written by a module which has never
    heard of the job — the storage adapter's own warning, a future stage's line —
    carries it all the same. The values were bounded when the context was set, so
    there is nothing to bound here.
    """
    record = _BASE_RECORD_FACTORY(*args, **kwargs)
    for name, value in _CORRELATION.get().items():
        setattr(record, name, value)
    return record


logging.setLogRecordFactory(_stamped)


@contextlib.contextmanager
def correlation(
    *, event_id: str | None = None, photo_id: str | None = None, job_key: str | None = None
) -> Iterator[None]:
    """Stamp the records written inside this block with the job they are about.

    A value that is absent is left off rather than written empty: a reader greps
    a value, and an empty one would match every record in the file. Every value
    that is present is bounded here, once, so no caller has to remember to.
    """
    given = {"event_id": event_id, "photo_id": photo_id, "job_key": job_key}
    token = _CORRELATION.set(
        {name: bounded(value) for name, value in given.items() if value is not None}
    )
    try:
        yield
    finally:
        _CORRELATION.reset(token)


def _message_of(record: logging.LogRecord) -> str:
    """``record.getMessage()``, bounded — and never a reason to drop the record.

    A log call whose arguments do not fit its format string raises inside
    ``getMessage``, and that failure would leave the formatter by the one door
    this module cannot police: the handler's error path, which prints the
    record's ``msg`` and ``args`` exactly as the caller wrote them. So the
    message is rendered defensively, and a call nobody can render becomes a line
    naming the format string — cut like every other line, because a format string
    is caller text too and this is the one path where the bound is applied by
    hand rather than by rendering.
    """
    try:
        rendered = record.getMessage()
    except Exception as exc:
        unrendered = f"<a message that could not be rendered: {type(exc).__name__}> {record.msg!r}"
        return unrendered[:MAX_MESSAGE_IN_LOG]
    return rendered[:MAX_MESSAGE_IN_LOG]


def format_record(record: logging.LogRecord) -> str:
    """One record as the line this service writes: JSON, over a closed set of fields.

    The closure is the point. A formatter that rendered ``record.__dict__`` would
    render every ``extra`` any caller ever attached — which is exactly how a
    key-position echo became 151,831 characters somewhere else — and one that
    printed a traceback would print an exception's own text, which is where a
    signed URL or a credential lives. So the fields are named here, the exception
    is named by its type alone, and the message is cut at
    :data:`MAX_MESSAGE_IN_LOG`.

    **The bound is applied here, where a field is copied, and not only where the
    correlation is set.** Those attribute names have two writers: :func:`correlation`,
    which bounds what it stamps, and an ``extra`` a caller attached, which
    bounds nothing — and ``logging`` only refuses an ``extra`` that would
    overwrite a name already on the record, so the fields are unprotected exactly
    where a job is not in flight. A bound that holds in one of two cases is not a
    bound, so every value this function copies is cut as it is copied.
    """
    line: dict[str, Any] = {
        "timestamp": datetime.fromtimestamp(record.created, tz=UTC).isoformat(),
        "level": record.levelname,
        "logger": record.name,
        "message": _message_of(record),
    }
    for name in (*_CORRELATION_FIELDS, STAGE_FIELD):
        value = getattr(record, name, None)
        if isinstance(value, str) and value:
            line[name] = bounded(value)
    if record.exc_info is not None and record.exc_info[0] is not None:
        line["error"] = record.exc_info[0].__name__
    return json.dumps(line)


class JsonFormatter(logging.Formatter):
    """The formatter :func:`install_logging` puts on the handler it installs."""

    def format(self, record: logging.LogRecord) -> str:
        return format_record(record)


class _BoundedStreamHandler(logging.StreamHandler):
    """The stream handler this service installs, with a bounded error path.

    ``Handler.handleError`` — what the logging module calls when a handler
    cannot write a record — prints the record's ``msg`` and ``args`` as the
    caller wrote them, which is the one place a log line's bound cannot be
    enforced by formatting: they never reach the formatter at all. Measured, that
    was 201,233 characters from a single malformed call. This answers for its own
    failures instead, and answers with where to look rather than with what it was
    writing.
    """

    def handleError(self, record: logging.LogRecord) -> None:  # noqa: N802 — the stdlib's name
        # A stream that is gone is not worth raising over: this is the path that
        # reports a failure, and a failure here has nowhere left to go.
        with contextlib.suppress(Exception):
            sys.stderr.write(
                f"--- logging error --- a {record.levelname} record from {record.name!r} could "
                f"not be written; its message and arguments are not rendered here\n"
            )


# The one handler this process installed, if it did. A process has one stream of
# records; a second handler would write each of them twice.
_installed: logging.Handler | None = None


def install_logging(level: str) -> logging.Handler:
    """Send this process's records to stderr, in the format this service writes.

    Called by both entrypoints — the API as its module is imported, the worker
    before it builds anything — because the alternative is what happened the
    first time: a formatter that is correct, tested, and installed on nothing.
    Installing rather than documenting is the difference between logs that are
    structured and logs that could be.

    Idempotent: both entrypoints call it and a process that installed it twice
    would write every line twice, so the handler is created once and the level it
    was last given is applied to the root logger. The level matters as much as
    the format — the root logger's default is WARNING, and a structured line
    nobody emits is no more useful than a plain one — so this sets it rather than
    leaving it to whoever imported first.

    Idempotent is not the same as final, and the guard says which it is: what is
    checked is whether the handler is still *attached*, not whether one was ever
    created. A migration library configuring logging from inside the process —
    ``logging.config.fileConfig``, which alembic runs — replaces the root
    logger's handlers rather than adding to them, and a sentinel that only
    remembered the creation would report a process as configured while it wrote
    plain text to a handler this service never chose. The handler is the same
    object when it is put back, so a caller holding the one it was given is
    holding the live one.

    Returns the handler, so a caller that wants to know what this process logs
    through has the object to look at.
    """
    global _installed
    root = logging.getLogger()
    if _installed is None:
        # stderr, because the container's stdout is the API's access log and the
        # worker's own records should not have to share a stream with it.
        _installed = _BoundedStreamHandler()
        _installed.setFormatter(JsonFormatter())
    if _installed not in root.handlers:
        root.addHandler(_installed)
    root.setLevel(level.upper())
    return _installed


# ── The metrics ───────────────────────────────────────────────────────────────

# What the consumer counts. Every one of them is already a field on
# `ConsumerCounters`; the collector below reads that dataclass rather than these
# being incremented beside it, which is what keeps one number from becoming two.
_CONSUMER_COUNTERS: Final[tuple[tuple[str, str], ...]] = (
    (f"{_PREFIX}_jobs_received_total", "received"),
    (f"{_PREFIX}_results_published_total", "published"),
    (f"{_PREFIX}_duplicate_deliveries_total", "duplicates"),
    (f"{_PREFIX}_retries_total", "retried"),
    (f"{_PREFIX}_messages_refused_total", "refused"),
    (f"{_PREFIX}_reused_job_keys_total", "reused_keys"),
    (f"{_PREFIX}_dlq_events_total", "dlq_events"),
)

# What the pipeline itself reports, and what no counter kept. Every label here is
# `category` and nothing else; see FAILURE_CATEGORIES for why nothing else can be.
_jobs_completed = Counter(
    f"{_PREFIX}_jobs_completed_total",
    "Jobs whose pipeline finished and whose completed result was published.",
)
_job_duration = Histogram(
    f"{_PREFIX}_job_processing_seconds",
    "Seconds one job's pipeline spent, from retrieval to the moment its result was published.",
    buckets=(0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0, 60.0),
)
_faces_detected = Counter(
    f"{_PREFIX}_faces_detected_total", "Faces detected across every job that got as far as one."
)
_matches = Counter(
    f"{_PREFIX}_matches_total",
    "Matches returned across every job, counting each user once per photo.",
)
_failures = Counter(
    f"{_PREFIX}_failures_total",
    "Failures the consumer classified, by the category it classified them into.",
    ["category"],
)


def failure_category(code: str) -> str:
    """The label value ``code`` is counted under: itself, or the ``other`` bucket.

    The whole bound is this function. A code is a class attribute of a failure
    type this service declares, so it is bounded by construction — but a code
    that arrives from anywhere else is not echoed into a label, because a label
    value a caller chooses is a label set that grows with the caller.

    ``str`` is what narrows the value to this service's own text: a ``str``
    subclass could otherwise answer ``in`` with its own rule and carry its
    identity into the exposition as a label. No call site can pass one today —
    every one of them is a class attribute literal — and this is what keeps that
    from mattering.
    """
    name = str(code)
    return name if name in FAILURE_CATEGORIES else UNKNOWN_CATEGORY


def record_failure(category: str, *, duration_seconds: float | None = None) -> None:
    """Count one classified failure, under the category it was classified into.

    ``duration_seconds`` is passed where the failure ended a pipeline attempt, so
    the histogram covers the jobs that failed as well as the ones that did not:
    a duration histogram that only ever saw successes would make a slow failure
    look like no failure at all.
    """
    _failures.labels(category=failure_category(category)).inc()
    if duration_seconds is not None:
        _job_duration.observe(duration_seconds)


def record_completion(*, duration_seconds: float, faces_detected: int, matches: int) -> None:
    """Count one job that finished, with what it found and how long it took.

    Faces and matches are added rather than counted one per job: a job that found
    two faces is two faces, and a counter that only ever moved by one would be a
    count of jobs under a name that says otherwise.
    """
    _jobs_completed.inc()
    _job_duration.observe(duration_seconds)
    _faces_detected.inc(faces_detected)
    _matches.inc(matches)


class _ConsumerCountersCollector:
    """The consumer's counters, read when the registry is scraped.

    A collector rather than seven more counters incremented beside the dataclass:
    the dataclass is what the consumer's own tests assert on and what the worker
    keeps, and a second set of numbers incremented in the same branches is a
    second set of numbers that can stop agreeing with it. Nothing is held but a
    reference, so a scrape reads the live values — and a process with no consumer
    has nothing to read, which is reported by the series being absent rather
    than by a metric frozen at zero.
    """

    def __init__(self) -> None:
        self._counters: ConsumerCounters | None = None

    def bind(self, counters: ConsumerCounters | None) -> None:
        self._counters = counters

    def collect(self) -> Iterator[CounterMetricFamily]:
        """One family per counter the consumer keeps; nothing when it has none."""
        if self._counters is None:
            return
        for name, attribute in _CONSUMER_COUNTERS:
            value = getattr(self._counters, attribute)
            yield CounterMetricFamily(
                name,
                f"What happened to the messages this worker took off the job queue: {attribute}.",
                value=float(value),
            )


_COLLECTOR: Final = _ConsumerCountersCollector()
REGISTRY.register(_COLLECTOR)


def export_consumer_counters(counters: ConsumerCounters | None) -> None:
    """Make ``counters`` the worker's numbers on the next scrape; ``None`` unbinds.

    One worker process runs one consumer, so the last one to ask is the one the
    exposition reports. ``None`` is the process that has none — the API — and it
    is what the tests use to put the registry back the way they found it.
    """
    _COLLECTOR.bind(counters)


def render_metrics() -> bytes:
    """The exposition, in Prometheus's text format, with its content type in tow."""
    return generate_latest(REGISTRY)
