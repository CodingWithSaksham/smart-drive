"""Consume event-photo jobs: run each one, then decide what its message deserves.

The last stage of the asynchronous pipeline and the only thing that runs it. It
long-polls the jobs queue, and for every message it decides three things: whether
the job is worth running at all, what the failures in the pipeline mean, and
whether the message may be acknowledged. The stages it drives decide nothing
about that — detection, matching and retrieval each report their own typed
failures, and result assembly publishes what it is handed.

**A job leaves the faces it detected behind, and that is deliberate.** Those
vectors are the one thing about a photograph that outlives its job: they are
written to ``event_faces`` immediately after detection, before matching and
before anything is published, so a user who registers after the event can be
matched against photographs this service has already processed and forgotten.
``database.models.EventFace`` records why *every* detected face is stored and not
only the unmatched ones; what belongs here is the placement, and the publish is
what makes it matter — a result that could not be sent is left for redelivery,
and the photograph's faces must be durable whether or not that delivery comes
back. That write is the vectors' one destination and the only place they are
kept: they are counted in the records around it and never written to one.

**The job queue carries a second type, and it names a user rather than a photo.**
A user who registers after an event asks for the photographs taken before they
did, and the API enqueues a ``scan_request`` for this worker to pick up. It has no
``job_key`` — there is no job to record as done — so it must never reach the
ledger, which is keyed by exactly that string: the branch in
:meth:`JobConsumer._process` is what keeps a registration out of
``processed_jobs``, and :meth:`JobConsumer._scan` is the whole of what happens to
one. The scan itself is ``indexer/retroactive.py``'s and the message it publishes
is ``indexer/presence.py``'s; what this module adds is the discipline it already
applies to a job's result — one presence per photograph the scan found, published
ten to a queue call (:class:`SqsPresencePublisher`, because the number of them is
what the stored table decides), and the acknowledgement only after the last of
them is on the queue. A request whose user
is gone, or whose stored vector belongs to another pipeline, is acknowledged
without a scan, because no redelivery can change either of those. A publish that
fails is a redelivery of the whole scan, which is safe: a presence is upserted
onto its own row downstream, so a second delivery corrects a distance rather than
adding a match.

**The acknowledgement rule is the one that matters: never delete before
publishing.** A deleted message is a photo nobody will ever be told about, so the
result reaches the queue first and the delete follows it. The window between the
two — a publish whose delete never happened — is what ``processed_jobs`` covers:
the message comes back, the ledger says the job is done, and the duplicate is
acknowledged without a second publish. Events is told that duplicate results are
possible regardless, because an at-least-once queue cannot promise otherwise.

**A failure's polarity decides a photo's fate, and both mistakes are real.**

* The job parsed and the failure is **permanent** — the object is not there, the
  bytes are not an image, the stored vectors are from another model — so a
  terminal ``failed`` result is published carrying the failure's ``code``, and
  the message is then deleted.
* The job parsed and the failure is **transient** — a 5xx from B2, a decoder that
  ran out of memory, inference failing for reasons about the worker rather than
  the photo — so nothing is published and nothing is deleted: redrive decides.
  ``InferenceError`` and ``IncompatibleVectorError`` carry neither ``code`` nor
  ``permanent``, unlike everything else on this path (R50), so both are named
  explicitly in :func:`classify_failure`: inference is transient, because the same
  photo may well succeed on a less-loaded worker, and an incompatible index is
  permanent, because no retry changes which vectors are stored.
* **The job did not parse** — an unparseable body, an unknown ``schema_version``,
  a contract failure — so there is nothing to correlate and nobody to tell.
  **Nothing is published and nothing is deleted.** A result carries ``job_key``,
  ``event_id`` and ``photo_id`` as required fields and an unparsed body holds none
  of them; the failure's bounded ``code`` (and, for a version this service does not
  speak, its bounded version echo) is logged and counted instead, and the message
  is left for redrive to carry to the DLQ. The echo is what separates "we do not
  speak your version" from "your body is garbage" in those logs.

  A ``job_key`` past the ledger's bound (:class:`JobKeyTooLongError`) joins that
  rule from the other end. The body parses, but no row can ever be written for
  it — ``job_key`` is the primary key — so the job can never be marked done, and
  every delivery would run the photo again with nothing recording that it had.
  That is the same "nobody to tell" situation reached through a parsable body:
  the job's outcome cannot be published as its own, because a later delivery
  could not recognise it as one already told. The refusal is raised before the
  claim rather than by the database, so the code an operator reads names the key
  and the bound instead of a database error that every delivery repeats.

Two consequences follow from that third rule and belong to the deployment rather
than to this module. **A job that ends in the DLQ un-published leaves the Events
service waiting forever** — nothing will ever tell it about that photo — so the
DLQ needs an alarm and Events' read model needs a timeout; both arrive in the
observability and deployment tasks of this plan, and this is the module that
makes them necessary. And the DLQ is where an operator's only evidence lives,
which is why a terminal failure is *not* deleted when its result could not be
published either: redrive still carries the payload to the DLQ.

The last delivery is the other half of that. A message whose
``ApproximateReceiveCount`` has reached the queue's redrive ``maxReceiveCount``
will not be delivered again, so a transient failure on it is treated as terminal:
the failure's code is published, the row is marked failed — and the message is
still not deleted, so redrive collects it and an operator keeps the evidence.
That is what makes the rule "never delete before publishing" rather than "always
delete after publishing" (R4).

**That rule needs the policy to exist, so the policy is required infrastructure
rather than decoration.** With no ``RedrivePolicy`` on the job queue there is no
``maxReceiveCount`` to read and no delivery is ever the last one: the terminal
result above is never published, a poisoned message is redelivered until the
queue's retention expires, nothing reaches a dead-letter queue, and the DLQ event
this module counts — the line an alarm is built on — never fires. A deployment
provisions the policy and the DLQ it names; the method that reads it is
:meth:`JobConsumer._redrive_max_receive_count`, which treats a missing or
unreadable policy as "no last delivery" rather than guessing a maximum of one.

**A publish failure is never turned into a terminal result.** The channel that
would announce the failure is the channel that just broke, so a job whose result
could not be sent is left for redelivery whatever the polarity of the send
failure. One of those is worth naming: a result is as large as the matches it
carries and the correlation strings it echoes, and nothing on this path bounds
the matches — the result that came out past SQS's 262,144-byte body cap is
refused before the send leaves, because a retry cannot shrink the body, and it
cannot be announced either, because the terminal result would carry the same
oversized strings. That job's outcome goes to the DLQ.

**Concurrency is bounded and inference runs off the loop.** ``worker_concurrency``
gates how many jobs this consumer runs at once, and the blocking dlib call is
pushed to a thread, so a batch of slow photos does not stop the consumer from
receiving. Both are configuration, never literals: the batch size, the long-poll
wait and the visibility timeout all come from ``config``.

**The visibility timeout is used as SQS uses it.** SQS measures the window that
decides when a message comes back from the instant it handed the message over,
and the claim this consumer writes is stamped later than that by however long the
message spent waiting for its turn. The window the claim gets is therefore the
visibility timeout *less that gap* (:func:`_staleness_window`), so a delivery SQS
is allowed to make is one the claim allows too — rather than one that is turned
away as "in flight", spends a delivery attempt, and at an even
``maxReceiveCount`` is never made again at all.

**One job cannot stop the consumer.** Each job runs under ``job_timeout_seconds``
(:meth:`JobConsumer._handle`), because a batch is one ``gather``: a job that never
returns would leave this process polling nothing while its metrics port went on
answering and its scrape target stayed green.

The counters on :class:`JobConsumer` are what an operator watches — messages
received, results published, duplicates acknowledged, jobs deferred for
redelivery, jobs refused outright, deliveries that reached their last attempt,
and job keys a second photo reused — and :mod:`observability` exports them as
metrics rather than counting them a second time: the exposition and the dataclass
are one number read twice.

**This module is where a job becomes followable, and it is also where the
pipeline's failures become categories.** Each stage the consumer drives writes
one record — receive, retrieval, inference, matching, publication — and all five
carry the job's ``event_id``, ``photo_id`` and ``job_key`` in the message *and*
on the record, the second through :mod:`observability`'s stamping, so a plain
handler and a structured one are both greppable for one job. Nothing else from
the job reaches a record: the object's bytes, the reference built out of
``bucket`` and ``object_key``, and the vectors the engine returns are counted and
never written. Every failure this module classifies is counted under its category
at the point it is classified, and the pipeline's own numbers — the duration, the
faces, the matches — are recorded where they are known.
"""

from __future__ import annotations

import asyncio
import json
import logging
import time
from dataclasses import dataclass
from typing import TYPE_CHECKING, Any, ClassVar, Final

from botocore.exceptions import BotoCoreError, ClientError
from sqlalchemy.exc import SQLAlchemyError

import observability
from database.models import JOB_KEY_MAX_CHARS, JobStatus
from database.repositories import (
    IncompatibleVectorError,
    claim_job,
    existing_job,
    mark_job_completed,
    mark_job_failed,
    registered_user,
    replace_event_faces,
)
from indexer.inference import InferenceError
from indexer.matching import match_faces
from indexer.pipeline import PipelineError, detect_faces
from indexer.presence import publish_presence
from indexer.results import publish_result
from indexer.retroactive import scan_faces
from observability import STAGE_FIELD, bounded
from s3.storage import StorageError
from schemas.messages import (
    ContractError,
    JobMessage,
    ScanRequestMessage,
    parse_job_queue_message,
)

if TYPE_CHECKING:
    from collections.abc import Mapping

    from sqlalchemy.ext.asyncio import AsyncSession

    from config import Config
    from indexer.inference import DetectedFace, InferenceEngine
    from s3.storage import S3Storage

logger = logging.getLogger(__name__)

# The largest body SQS accepts, in bytes. Measured rather than remembered: the
# send is refused for anything past it, and a body of exactly this size is
# accepted. It is a guard and not a guarantee — the length is checked before the
# send so an over-long result is classified as what it is instead of being read
# back out of a service error.
MAX_MESSAGE_BYTES: Final = 262_144

# The system attribute the receive asks for: the count decides the last
# delivery. Requested by its older name because botocore 1.43's
# `MessageSystemAttributeNames` is documented as the current spelling, but
# LocalStack 3.0 answers `Attributes` only when `AttributeNames` is given, and
# real SQS honours both.
#
# `SentTimestamp` used to be asked for here as well, so that this worker could
# measure a queue age of its own. It is gone: real SQS publishes
# `ApproximateAgeOfOldestMessage` on the queue itself, continuously and whether
# or not any worker is running, so a reading computed here would be a worse copy
# of a number the platform already has — one that only moves when this process
# polls, and that a scrape has to reach this process to see at all.
#
# Measured, because the claim matters and is not quite universal: LocalStack 3.0
# — the stack `docker-compose.test.yml` runs — refuses the name outright with
# `InvalidAttributeName`, and does not list it under `AttributeNames=["All"]`.
# So an alarm on it is a property of the deployment's own queue and cannot be
# exercised against this stack; nothing here depends on it either way.
_RECEIVE_COUNT_ATTRIBUTE: Final = "ApproximateReceiveCount"

# The two queues this module can be let down by, and the code each failure
# carries. The name says which channel broke, because an operator alarms on one
# of them: the results queue is where results are published, and the job queue is
# where messages are read, acknowledged and asked about their redrive policy.
# Both codes are one code each rather than one per call, because the two job-queue
# calls — the acknowledgement and the policy read — are one event to whoever is
# paged: the channel this consumer reads is not answering, and the message is left
# for redelivery either way.
RESULTS_QUEUE_ERROR: Final = "results_queue_error"
JOB_QUEUE_ERROR: Final = "job_queue_error"


class ResultTooLargeError(Exception):
    """The assembled result cannot fit in an SQS message.

    ``code`` and ``permanent`` follow the shape of the other taxonomies on this
    path, and the polarity is the point: the body is a function of the job's own
    correlation strings, so delivering the message again produces the same
    oversized result. A retry cannot help, and neither can a terminal result —
    it would carry the same strings — so the message is left for redrive and the
    DLQ is where its outcome can be seen.
    """

    code: ClassVar[str] = "result_too_large"
    permanent: ClassVar[bool] = True


class JobKeyTooLongError(ContractError):
    """The job's key cannot be stored, so the job can never be recorded as done.

    ``processed_jobs.job_key`` is the primary key, and the ledger has a bound
    (``database.models.JOB_KEY_MAX_CHARS``, stated for PostgreSQL's btree limit);
    a producer's key past it has no row waiting for it. That makes this a
    contract failure rather than a database one: the key is what a producer
    controls, and how it is spelled is the producer's business, but *how much* of
    it this deployment can store is this deployment's own fact — which is why the
    check lives here, next to the claim, and not in ``schemas.messages``, whose
    contract bounds no field by design.

    It is permanent, and it reuses the contract family's own ``invalid_message``
    code rather than inventing a name: a producer acts on this exactly as it does
    on any other message this deployment refuses, and the failure's type and its
    own bounded text are what tell an operator in the log which refusal this was.
    """


@dataclass(frozen=True)
class Failure:
    """What a caught failure means for the message it interrupted.

    ``code`` is the machine-readable name that reaches Events when the failure is
    permanent, and the log record either way. ``permanent`` is whether delivering
    the message again could ever produce a different answer.
    """

    code: str
    permanent: bool


def classify_failure(exc: BaseException) -> Failure:
    """The code and polarity of a failure raised while a job was running.

    Two failures are named explicitly because they are the two that carry
    neither ``code`` nor ``permanent`` (R50) — everything else on this path was
    built with both, and a handler that reached for ``exc.code`` would lose a job
    to an ``AttributeError`` rather than classify it. ``InferenceError`` is
    transient: inference fails for reasons that are often about the worker rather
    than the photo, and a retry may well succeed. ``IncompatibleVectorError`` is
    permanent: no redelivery changes which vectors are stored.

    ``TimeoutError`` is named for the same reason and with the same polarity: it
    is what the per-job bound raises (:meth:`JobConsumer._handle`), and like
    inference it says something about this attempt rather than about the photo —
    a job that timed out on a loaded worker may finish on an idle one. The name
    is distinct so that an operator can see how often the bound is what ended a
    job, rather than reading it as an unclassified failure.

    Everything that is not recognised is transient, which is the stance
    ``s3/storage.py`` documents for the same reason — a permanent mark would
    discard the photo silently, while a retry that cannot succeed ends in the
    DLQ where a person can see it.

    A queue-client failure classified here is the **results queue's** — the
    publish path this function was written for, which was the only queue call in
    this module at the time. The calls on the job queue are classified by
    :func:`classify_job_queue_failure`, which names them for the queue they
    actually involved; an operator paged on ``results_queue_error`` must be
    looking at the results queue.
    """
    if isinstance(exc, IncompatibleVectorError):
        return Failure("incompatible_vector", permanent=True)
    if isinstance(exc, InferenceError):
        return Failure("inference_error", permanent=False)
    if isinstance(exc, TimeoutError):
        return Failure("job_timeout", permanent=False)
    if isinstance(exc, (BatchPublishError, ResultTooLargeError, StorageError, PipelineError)):
        return Failure(exc.code, permanent=exc.permanent)
    if isinstance(exc, SQLAlchemyError):
        return Failure("database_error", permanent=False)
    if isinstance(exc, (ClientError, BotoCoreError)):
        return Failure(RESULTS_QUEUE_ERROR, permanent=False)
    return Failure("unclassified_error", permanent=False)


def classify_job_queue_failure(exc: BaseException) -> Failure:
    """The code and polarity of a failure from a call against the job queue.

    The classifier above names every queue-client failure for the results queue,
    because the publish was the only queue call this module made when it was
    written. There are three now, and only that one publishes: the acknowledgement
    (:meth:`JobConsumer._delete`) and the redrive policy read
    (:meth:`JobConsumer._redrive_max_receive_count`) are calls against the queue
    this consumer *reads*, and naming them for the results queue paged whoever
    alarms on the results queue for a job-queue failure — and put a queue into the
    log that the failure never involved.

    Which queue a call was against is the call site's fact rather than the
    exception's: a ``ClientError`` says what the service answered, never what was
    asked. So the two job-queue call sites classify through here, and everything
    that is not a queue-client failure — a database error, a pipeline failure, an
    unrecognised type — classifies exactly as it does through
    :func:`classify_failure`. The polarity is unchanged and unchanged *by the
    queue*: a queue that will not answer is a reason to redeliver whether it is
    the one this consumer reads or the one it publishes to.
    """
    if isinstance(exc, (ClientError, BotoCoreError)):
        return Failure(JOB_QUEUE_ERROR, permanent=False)
    return classify_failure(exc)


class SqsResultPublisher:
    """One job's publisher: sends the body once and keeps the id SQS gave it.

    ``publish_result`` deliberately returns nothing, so the ``MessageId`` the
    ledger records has to be retained here, on the object the publish went
    through. That object is created per job — see
    :meth:`JobConsumer._new_publisher` — because a single adapter shared between
    concurrent jobs would be one field written by every send and read by every
    completion, and the row would keep whichever id happened to be there.
    """

    def __init__(self, *, client: Any, queue_url: str) -> None:
        self._client = client
        self._queue_url = queue_url
        self.message_id: str | None = None

    async def __call__(self, body: str) -> None:
        """Send ``body``, or raise — an SQS refusal is the caller's to classify.

        The size guard runs before the send: it is the one publish failure that
        is permanent, and it is decided here rather than read back out of a
        service error's text. ``message_id`` stays ``None`` if the response
        carries no id — a queue that answers without one is a fact about the
        response, and the column that records it is nullable for exactly that.
        """
        if len(body.encode()) > MAX_MESSAGE_BYTES:
            raise ResultTooLargeError(
                f"the result body is {len(body.encode())} bytes, "
                f"over the {MAX_MESSAGE_BYTES}-byte limit"
            )
        response = await self._client.send_message(QueueUrl=self._queue_url, MessageBody=body)
        message_id = response.get("MessageId")
        self.message_id = message_id if isinstance(message_id, str) else None


# The most messages one ``SendMessageBatch`` call may carry. SQS refuses a
# larger batch rather than trimming it, so this is the platform's number and not
# a tuning knob: a scan publishes as many calls as the number needs.
_MAX_BATCH_MESSAGES: Final = 10


class BatchPublishError(Exception):
    """The queue took part of a batch, so the batch did not land whole.

    ``SendMessageBatch`` answers with a per-entry ``Failed`` list rather than
    refusing the call, so a batch can come back half-applied and only a caller
    that reads the list can tell. For a scan's presences that has to read as a
    failure: the request is acknowledged once every presence is on the queue,
    and an entry the queue would not take is a photograph the waiting user is
    never told about — whatever the other nine entries did.

    ``code`` and ``permanent`` follow the shape of the other taxonomies on this
    path, and the code is the results queue's own: the channel that failed is the
    one an operator alarms on, and nothing about the request is wrong, so the
    redelivery that re-runs the scan and publishes again is the whole answer.
    Republishing is safe — a presence is upserted onto its own row downstream, so
    a second delivery corrects a distance rather than adding a match.
    """

    code: ClassVar[str] = RESULTS_QUEUE_ERROR
    permanent: ClassVar[bool] = False


class SqsPresencePublisher:
    """A scan's presences, published ten to a call instead of a round trip each.

    A scan is the one path here whose length is not one message: it publishes a
    presence per photograph the user was found in, and nothing bounds how many
    that is. Awaiting a ``send_message`` per presence made that length a serial
    round trip each — measured at roughly 30 ms against a queue, so a few
    thousand photographs ran past ``job_timeout_seconds``, and the delivery SQS
    made after the visibility window re-ran the scan and started again from the
    first photograph, until redrive carried the request to the dead-letter queue
    with the user's answer never sent. ``SendMessageBatch`` carries ten of them
    per call, in the order the scan returned them.

    It is a ``Publisher`` like any other — ``indexer/presence.py`` hands it one
    body and learns nothing about batching — and the one thing its caller has to
    know is that a body may still be held when that call returns:
    :meth:`flush` is what puts the tail on the queue, and the scan calls it
    before it acknowledges the request.

    **Nothing is deleted until every publish has succeeded**, which stays true
    across batches: a refusal raises out of the call that was being made, so the
    batches after it are never attempted and the request is left for redelivery.
    The scan then runs again from the start, and the presences already published
    are upserted onto their own rows downstream rather than duplicated.
    """

    def __init__(self, *, client: Any, queue_url: str) -> None:
        self._client = client
        self._queue_url = queue_url
        self._held: list[str] = []

    async def __call__(self, body: str) -> None:
        """Hold ``body`` for the next batch, sending one once the batch is full."""
        self._held.append(body)
        if len(self._held) >= _MAX_BATCH_MESSAGES:
            await self.flush()

    async def flush(self) -> None:
        """Send everything held, or raise — the caller's message stays unacknowledged.

        The batch is taken out of the buffer before the call, so a refusal cannot
        re-send it from a second flush. Nothing reads the buffer after a raise
        either: the failure leaves the scan for redelivery, which starts from an
        empty publisher rather than from whatever was held here.
        """
        if not self._held:
            return
        batch, self._held = self._held, []
        response = await self._client.send_message_batch(
            QueueUrl=self._queue_url,
            Entries=[{"Id": str(index), "MessageBody": body} for index, body in enumerate(batch)],
        )
        failed = response.get("Failed")
        if failed:
            raise BatchPublishError(
                f"the queue refused {len(failed)} of the {len(batch)} messages in a batch"
            )


@dataclass
class ConsumerCounters:
    """What happened to the messages this consumer took off the queue.

    Seven outcomes, and they are meant to be read together: a rise in ``retried``
    with a flat ``dlq_events`` is a service having a bad minute, a rise in
    ``refused`` is a producer sending something this deployment cannot read or
    key, and a rise in ``reused_keys`` is a producer using one key for two
    photos. One thing that happens to a message is deliberately not here — a
    delivery that found another worker's claim is left on the queue and logged,
    not counted, because nothing about the job has been decided by it.
    """

    received: int = 0
    published: int = 0
    duplicates: int = 0
    retried: int = 0
    refused: int = 0
    reused_keys: int = 0
    dlq_events: int = 0


class JobConsumer:
    """The worker's job loop: poll, run, publish, acknowledge — or leave it for SQS.

    Every collaborator is injected: the SQS client (whose lifecycle the caller
    owns — one client per event loop, closed when the worker stops), the
    settings, the storage adapter, the face engine and the session factory. The
    consumer builds none of them and holds no module-global state, so a test
    hands it doubles and the entrypoint hands it the process's singletons.
    """

    def __init__(
        self,
        *,
        client: Any,
        settings: Config,
        storage: S3Storage,
        engine: InferenceEngine,
        session_factory: Any,
    ) -> None:
        self._client = client
        self._settings = settings
        self._storage = storage
        self._engine = engine
        self._session_factory = session_factory
        self._queue_url = str(settings.sqs_job_queue_url)
        self._results_queue_url = str(settings.sqs_results_queue_url)
        self._jobs = asyncio.Semaphore(settings.worker_concurrency)
        self._stopping = asyncio.Event()
        self._redrive_resolved = False
        self._max_receive_count: int | None = None
        self.counters = ConsumerCounters()
        # One worker process runs one consumer, so binding here is what makes the
        # counters above the numbers the exposition reports — and it means an
        # entrypoint that builds a consumer never has to remember to.
        observability.export_consumer_counters(self.counters)

    async def run(self) -> None:
        """Poll until :meth:`stop` is called, finishing the batch in hand first.

        A batch that is already running is never cancelled: the jobs in it hold
        claims and are waiting on publish, and dropping them mid-flight is how a
        message ends up acknowledged with no result. So the flag is read between
        polls, and a batch completes before the loop returns.

        With ``sqs_wait_time_seconds`` at 0 — short polling — an idle queue
        returns at once and this loop spins as fast as the network allows. That
        is the configured behaviour rather than something hidden here: the
        setting's default is a 20-second long poll, which is what keeps an idle
        worker quiet.
        """
        while not self._stopping.is_set():
            await self.poll_once()

    def stop(self) -> None:
        """Ask the loop to finish: the batch in flight completes, no new poll starts."""
        self._stopping.set()

    async def poll_once(self) -> int:
        """Receive one batch and process it to completion, returning how many arrived.

        One poll, so a caller — the tests, or an entrypoint that wants a bounded
        unit of work — can drive the consumer without a clock. A receive failure
        propagates: a worker that cannot reach its queue is not working, and
        spinning on it quietly would hide that.

        The batch is received whole and then run under ``worker_concurrency``, so
        with a batch larger than that bound its later messages wait for a slot
        with their visibility already running. That is safe — a message waiting
        here is not claimed, so a redelivery of it is simply handled by whichever
        worker claims it first — but it costs delivery attempts, and the claim's
        staleness window is what pays for it: see :func:`_staleness_window`,
        which measures the window from the instant below rather than from the
        claim, so a message that waited for a slot is not protected past the
        moment SQS may redeliver it.
        """
        response = await self._client.receive_message(
            QueueUrl=self._queue_url,
            MaxNumberOfMessages=self._settings.sqs_max_messages,
            WaitTimeSeconds=self._settings.sqs_wait_time_seconds,
            VisibilityTimeout=self._settings.sqs_visibility_timeout_seconds,
            AttributeNames=[_RECEIVE_COUNT_ATTRIBUTE],
        )
        # The instant SQS started each message's visibility window, as this
        # process saw it: one reading for the batch, because they were handed
        # over together. Everything in a message's claim that happens after this
        # — the parse, the session, the wait for a slot — is inside the gap the
        # window is reduced by.
        received_at = time.monotonic()
        messages = response.get("Messages") or []
        self.counters.received += len(messages)
        if messages:
            await asyncio.gather(*(self._handle(message, received_at) for message in messages))
        return len(messages)

    async def _handle(self, message: Mapping[str, Any], received_at: float) -> None:
        """Run one message under the concurrency bound, and never let it raise.

        The catch-all is deliberate: one job's failure must not take down the
        consumer for every other job, and an exception this class did not
        anticipate is classified as transient like any other — nothing is
        published, nothing is deleted, and the message is redelivered. Only
        ``CancelledError`` escapes, because a shutdown is not a job failure.

        Everything that runs *after* a result has been published absorbs its own
        failure: the terminal mark and the delete each catch what they raise.
        That is what makes this clause's DLQ event honest — a failure arriving
        here happened before anything was announced for the job, so a delivery at
        the redrive limit is one redrive will collect with nobody told.

        **The job is bounded in time, and that bound is what keeps this consumer
        receiving.** A job that never returns would hold the batch's ``gather``
        open for ever, so ``poll_once`` would never return and ``run`` would
        never poll again: the process keeps answering its metrics port, the
        scrape target's ``up`` alert stays green, and nothing it says names the
        stall — ``stop`` cannot help either, being a flag read between polls.
        ``job_timeout_seconds`` is that bound, and the failure it produces is
        classified like any other: the message is left for redelivery, the claim
        stays where it is (stale in its own time, and re-claimable then), and a
        delivery at the redrive limit is counted as the DLQ event it is. Work
        already handed to a thread cannot be interrupted, so a detection that
        timed out finishes into a result nobody reads; what the bound buys is
        that this process starts its next poll.

        The bound and the paragraph above meet in one corner, and it is named
        rather than claimed away: the bound covers the whole job, so it can fire
        in the milliseconds between the publish returning and the terminal mark
        committing. A job in that corner has had its result sent, and this
        clause then reports it as one nothing was announced for — an over-count
        of one delivery, and a DLQ event for a job Events has heard about. The
        bound is deliberately not narrowed to the stages before the publish:
        an unbounded publish is the stall this paragraph exists to prevent, and
        a duplicate result is what the contract already tells Events to expect.

        ``received_at`` is the instant this batch was received, carried to the
        claim because that is where the window SQS measures starts.
        """
        async with self._jobs:
            try:
                async with asyncio.timeout(self._settings.job_timeout_seconds):
                    await self._process(message, received_at)
            except Exception as exc:
                failure = classify_failure(exc)
                self.counters.retried += 1
                observability.record_failure(failure.code)
                logger.warning(
                    "A job could not be handled at all (type=%s, code=%s): "
                    "the message is left for redelivery",
                    type(exc).__name__,
                    failure.code,
                )
                await self._note_if_last_delivery(message, failure.code)

    async def _process(self, message: Mapping[str, Any], received_at: float) -> None:
        """From a queue message to whatever it deserves: a result, or redelivery."""
        body = message.get("Body")
        if not isinstance(body, (str, bytes)):
            # Not a job: there is no body to parse and nothing to correlate.
            self.counters.refused += 1
            observability.record_failure("invalid_message")
            logger.error(
                "A message carried no body this service can read (code=%s): left for redrive",
                "invalid_message",
            )
            await self._note_if_last_delivery(message, "invalid_message")
            return

        try:
            parsed = parse_job_queue_message(body)
            # The contract bounds no field, so the one bound this deployment has
            # to state itself is checked here, where a contract violation is
            # refused: a key past the ledger's bound would otherwise be
            # discovered by the database, inside the claim, as a
            # ``database_error`` that repeats on every delivery. A scan request
            # has no key to bound — it is not a job and never reaches the claim.
            if isinstance(parsed, JobMessage):
                _require_storable_job_key(parsed.job_key)
        except ContractError as exc:
            # The contract's own failures carry bounded text by construction —
            # a field name, a version-shaped echo — and the key bound's carries
            # the key's length rather than the key, so this is the one exception
            # type whose text may be logged. Nothing else from the body reaches a
            # log.
            self.counters.refused += 1
            observability.record_failure(exc.code)
            logger.error(
                "A message was refused and left for redrive (code=%s, type=%s): %s",
                exc.code,
                type(exc).__name__,
                exc,
            )
            await self._note_if_last_delivery(message, exc.code)
            return

        if isinstance(parsed, ScanRequestMessage):
            # A scan request names a user rather than a photo and carries no
            # ``job_key``, so the ledger — keyed by exactly that string — must
            # never see it. This branch is the whole of that rule, and it is
            # before the claim rather than around it: there is no key to claim.
            async with self._session_factory() as session:
                await self._scan(session, message, parsed)
            return

        # The dispatcher's other type was answered above, so what is left is the
        # job the rest of this module is about.
        job = parsed

        # Everything the job goes on to write — this module's own stage records
        # and anything a stage logs underneath it — is stamped with the three
        # values it is known by, from here to the end of its handling.
        with observability.correlation(
            event_id=job.event_id, photo_id=job.photo_id, job_key=job.job_key
        ):
            logger.info(
                "A job was received (stage=%s, event_id=%s, photo_id=%s, job_key=%s)",
                "receive",
                *_correlation_of(job),
                extra={STAGE_FIELD: "receive"},
            )
            async with self._session_factory() as session:
                claimed = await claim_job(
                    session,
                    job.job_key,
                    job.event_id,
                    job.photo_id,
                    stale_after_seconds=_staleness_window(
                        self._settings.sqs_visibility_timeout_seconds, received_at
                    ),
                )
                if not claimed:
                    await self._settle_duplicate(session, message, job)
                    return
                await self._run(session, message, job)

    async def _scan(
        self,
        session: AsyncSession,
        message: Mapping[str, Any],
        request: ScanRequestMessage,
    ) -> None:
        """Run the scan a registration asked for, and acknowledge only once it has been published.

        Four steps, and the order of the last two is the whole guarantee. The
        registration is read (:func:`~database.repositories.registered_user`),
        the stored event faces are scanned
        (:func:`~indexer.retroactive.scan_faces`), one presence is published per
        photograph the scan found (``indexer/presence.py``), and the message is
        deleted only after the last of them reached the queue. The presences go
        out in batches (:class:`SqsPresencePublisher`) and the flush below is
        what publishes the tail, so what a failure can leave behind is a partial
        batch rather than a partial message. A publish failure is therefore a
        redelivery rather than a silence: the message comes back, the whole scan
        runs again, and each presence is upserted onto its own row downstream —
        correcting a distance rather than adding a match.

        Two outcomes are answers rather than errors, and both are acknowledged
        for the same reason: no redelivery can change either of them.

        * **The user is not registered.** The registration can be replaced or
          removed between the API writing this request and the worker reading it,
          and what is left is a request about nobody. Acknowledged, logged, and
          not left to spend the redrive policy's deliveries on a user who is
          gone — and not counted as a refusal either, because nothing about the
          message is wrong.
        * **The user's vector is from another pipeline.** The row records the
          identity triple that produced it; the scan searches the faces written
          under the deployment's own. When the two differ the vector is not
          comparable with those faces, so every distance the scan would return is
          a number between two pipelines — and a *false* presence is worse than a
          missed one, because Events attaches it to a real photograph and a
          presence cannot be withdrawn. The scan is therefore not run at all, and
          the skip is logged with the user it was for; registering again is the
          path back (``docs/model-upgrade.md`` §8). The window this can happen in
          is a deployment that lands between a registration and its scan.

        Nothing here counts: the consumer's counters are the *job* path's
        outcomes — results published, duplicates acknowledged — and a presence is
        deliberately not a result (``schemas.messages``). A scan's messages are
        received like any other, and a failure of theirs is retried or carried to
        the DLQ by the rules that already exist.
        """
        user = await registered_user(session, request.user_id)
        if user is None:
            logger.info(
                "A scan request named a user who is not registered (user_id=%s): acknowledged",
                request.user_id,
            )
            await self._delete(message)
            return

        # Both sides are read through ``Config.identity``'s own key names: the
        # deployed half is that mapping, and the recorded half is the same
        # components read off the row. A fourth component is therefore compared
        # here the moment it is added there — where a hand-spelled second triple
        # would have gone on comparing three and ranking two pipelines' vectors
        # against each other, which is the failure this whole check exists for.
        deployed = self._settings.identity
        recorded = {component: getattr(user, component) for component in deployed}
        if recorded != deployed:
            logger.warning(
                "A scan request's user was registered under another pipeline (user_id=%s, "
                "recorded=%s, deployed=%s): the scan is skipped rather than ranking "
                "vectors from two pipelines against each other",
                request.user_id,
                recorded,
                deployed,
            )
            await self._delete(message)
            return

        found = await scan_faces(session, user.embedding, settings=self._settings)
        # One batching publisher for the scan rather than the per-job result
        # publisher: this is the path whose number of messages the data decides,
        # so it goes out ten to a call. The flush is what publishes the tail —
        # the photographs that did not fill a batch — and it happens before the
        # delete below, which is this path's half of the rule the job path
        # states: the acknowledgement comes after the last publish, never before.
        publisher = SqsPresencePublisher(client=self._client, queue_url=self._results_queue_url)
        for event_id, photo_id, distance in found:
            await publish_presence(
                publisher=publisher,
                event_id=event_id,
                photo_id=photo_id,
                user_id=request.user_id,
                distance=distance,
            )
        await publisher.flush()
        logger.info(
            "A scan finished (user_id=%s, photographs=%d): one presence published for each",
            request.user_id,
            len(found),
        )
        await self._delete(message)

    async def _settle_duplicate(
        self, session: AsyncSession, message: Mapping[str, Any], job: JobMessage
    ) -> None:
        """A job this consumer did not get to claim: acknowledge it, or leave it be.

        A terminal row *for this job* means a result has already been published,
        so the delivery is acknowledged without running anything — that is the
        crash window between publish and delete, and the reason a duplicate
        delivery does not produce a second result. A row that is still
        ``processing`` means another worker holds the job; nothing is deleted,
        because deleting it would drop the job if that worker died, and the
        delivery will come back to find the row terminal or stale.

        A terminal row for a *different* job is neither of those. The ledger is
        keyed by ``job_key``, which the producer owns — the contract records the
        ``evt:<event_id>/photo:<photo_id>`` convention and does not enforce it —
        so two photos can arrive under one key, and the second would otherwise be
        acknowledged as a duplicate of a job that is not its own: deleted with no
        result published and nothing left for redrive to collect. The row carries
        both identities, so the two are told apart and the second is left where
        an operator can see it, at the cost of comparing two strings.
        """
        record = await existing_job(session, job.job_key)
        if record is None or record.status is JobStatus.PROCESSING:
            logger.info(
                "A job is already in flight; the delivery is left to redelivery (job_key=%s)",
                bounded(job.job_key),
            )
            # Nothing is published for this message either, so if this was the
            # last delivery it is bound for the DLQ unannounced — the outcome the
            # alarm exists for, and the only place it is visible from.
            await self._note_if_last_delivery(message, "job_in_flight", job_key=job.job_key)
            return
        if (record.event_id, record.photo_id) != (job.event_id, job.photo_id):
            self.counters.reused_keys += 1
            observability.record_failure("reused_job_key")
            logger.error(
                "A job_key was reused for another photo (code=%s, job_key=%s, "
                "recorded=%s/%s, arriving=%s/%s): left for redrive",
                "reused_job_key",
                bounded(job.job_key),
                bounded(record.event_id),
                bounded(record.photo_id),
                bounded(job.event_id),
                bounded(job.photo_id),
            )
            await self._note_if_last_delivery(message, "reused_job_key", job_key=job.job_key)
            return
        self.counters.duplicates += 1
        logger.info(
            "A finished job was delivered again (job_key=%s, status=%s): acknowledged",
            bounded(job.job_key),
            record.status,
        )
        await self._delete(message)

    async def _run(
        self, session: AsyncSession, message: Mapping[str, Any], job: JobMessage
    ) -> None:
        """The pipeline for one claimed job, and the decision its outcome forces.

        Each stage leaves one record behind, and the record is what makes a job
        followable rather than merely reported: the stage's own count is in the
        message, and the job's correlation is both there and on the record. The
        duration is measured from the first stage to the last, and a failure is
        timed with it — a histogram that only ever saw successes would make a
        pipeline that is slow *and* broken look like one that is neither.

        Where the face write sits among the stages is this method's decision: the
        faces go to ``event_faces``
        (:func:`~database.repositories.replace_event_faces`) after detection,
        before the index is queried and before the result is published. Matching
        runs afterwards so it is matching a photograph whose faces are already
        durable, and the publish is last because the faces have to be durable by
        the time a result could be sent at all. Storing them is not a stage of
        its own and writes no record of its own — the face count it stores is the
        one the inference record above and the result below already carry.
        """
        started = time.monotonic()
        faces: list[DetectedFace] | None = None
        try:
            image = await self._storage.download_image(_reference(job))
            logger.info(
                "The photo was retrieved (stage=%s, event_id=%s, photo_id=%s, job_key=%s, "
                "image_bytes=%d)",
                "retrieval",
                *_correlation_of(job),
                len(image),
                extra={STAGE_FIELD: "retrieval"},
            )
            # dlib blocks, so it runs on a thread: a batch of slow photos must not
            # stop this consumer from receiving the next one. The thread inherits
            # the job's correlation, so what it writes is still followable.
            faces = await asyncio.to_thread(
                detect_faces, image, engine=self._engine, settings=self._settings
            )
            logger.info(
                "Inference finished (stage=%s, event_id=%s, photo_id=%s, job_key=%s, "
                "faces_detected=%d)",
                "inference",
                *_correlation_of(job),
                len(faces),
                extra={STAGE_FIELD: "inference"},
            )
            # The faces are written down before anything is matched against them
            # and before anything is published, because the vectors are all a
            # later registration can be matched against: the photograph is let go
            # at the end of this job, and a publish that failed would otherwise
            # leave it with no stored face at all. Every detected face is stored,
            # not only the unmatched ones — a face that matched somebody else is
            # still evidence for a second user it resembles.
            await replace_event_faces(
                session,
                event_id=job.event_id,
                photo_id=job.photo_id,
                embeddings=[face.embedding for face in faces],
                **self._settings.identity,
            )
            matches = await match_faces(session, faces, settings=self._settings)
            logger.info(
                "Matching finished (stage=%s, event_id=%s, photo_id=%s, job_key=%s, matches=%d)",
                "matching",
                *_correlation_of(job),
                len(matches),
                extra={STAGE_FIELD: "matching"},
            )
        except Exception as exc:
            observability.record_failure(
                classify_failure(exc).code, duration_seconds=time.monotonic() - started
            )
            await self._settle_failure(session, message, job, exc, faces)
            return

        publisher = self._new_publisher()
        try:
            await publish_result(
                job,
                publisher=publisher,
                faces_detected=len(faces),
                matches=matches,
            )
        except Exception as exc:
            await self._settle_publish_failure(
                message, job, exc, duration_seconds=time.monotonic() - started
            )
            return
        self.counters.published += 1
        logger.info(
            "The result was published (stage=%s, event_id=%s, photo_id=%s, job_key=%s, status=%s)",
            "publication",
            *_correlation_of(job),
            "completed",
            extra={STAGE_FIELD: "publication"},
        )
        observability.record_completion(
            duration_seconds=time.monotonic() - started,
            faces_detected=len(faces),
            matches=len(matches),
        )

        if not await self._record_terminal(
            session, job, status=JobStatus.COMPLETED, result_id=publisher.message_id
        ):
            return
        await self._delete(message)

    async def _settle_failure(
        self,
        session: AsyncSession,
        message: Mapping[str, Any],
        job: JobMessage,
        exc: BaseException,
        faces: list[DetectedFace] | None,
    ) -> None:
        """What a failed job does: retry, or publish the code and stop.

        A transient failure short of the last delivery is simply left: the log
        names the type and the code, and the message stays for redrive. Anything
        else is terminal — a permanent failure, or a transient one on the
        delivery redrive will not repeat — and publishes the failure's code. The
        face count is passed when detection had got as far as counting: the
        contract does not cross-check it, so a result assembled without it would
        report zero beside a photo that was read.
        """
        failure = classify_failure(exc)
        last_delivery = await self._is_last_delivery(message)
        if not failure.permanent and not last_delivery:
            self.counters.retried += 1
            logger.warning(
                "A job failed and will be redelivered (job_key=%s, type=%s, code=%s)",
                bounded(job.job_key),
                type(exc).__name__,
                failure.code,
            )
            return

        # A database failure is one of the failures that reaches here, and the
        # transaction it aborted is this session's: PostgreSQL refuses every
        # statement after one fails until the transaction is rolled back, and the
        # mark below is a statement. The claim was committed before the pipeline
        # ran, so rolling back discards nothing.
        await session.rollback()

        # The type and the code, never the exception: a failure raised underneath
        # this service carries caller text of any shape, and printing it is how a
        # signed URL reaches a log.
        logger.error(
            "A job's failure is terminal (job_key=%s, type=%s, code=%s, last_delivery=%s)",
            bounded(job.job_key),
            type(exc).__name__,
            failure.code,
            last_delivery,
        )

        publisher = self._new_publisher()
        try:
            await publish_result(
                job,
                publisher=publisher,
                faces_detected=0 if faces is None else len(faces),
                error=failure.code,
            )
        except Exception as publish_exc:
            # The channel that would report the failure is the one that broke.
            # Nothing is marked and nothing is deleted: the job has no result,
            # and the message goes to the DLQ rather than disappearing.
            await self._settle_publish_failure(message, job, publish_exc)
            return
        self.counters.published += 1
        logger.info(
            "The result was published (stage=%s, event_id=%s, photo_id=%s, job_key=%s, status=%s)",
            "publication",
            *_correlation_of(job),
            "failed",
            extra={STAGE_FIELD: "publication"},
        )

        if not await self._record_terminal(
            session, job, status=JobStatus.FAILED, result_id=publisher.message_id
        ):
            return
        if last_delivery:
            # Terminal for Events, but the message stays: redrive moves it to the
            # DLQ, and an operator keeps the payload that caused this.
            self._note_dlq_event(message, failure.code, job_key=job.job_key)
            return
        await self._delete(message)

    async def _record_terminal(
        self,
        session: AsyncSession,
        job: JobMessage,
        *,
        status: JobStatus,
        result_id: str | None,
    ) -> bool:
        """Write the row that says this job is finished, or leave the message for redelivery.

        A result has already been published by the time this runs, so a ledger
        that will not take the write is not a reason to acknowledge the message:
        it stays, comes back after the visibility timeout, finds its claim stale
        and runs again — publishing a second result for a job Events has already
        heard about. That is the residual window of publish-then-mark under an
        at-least-once queue, and it is why the contract says Events must tolerate
        duplicate results; what this method guarantees is only that a failure
        here is reported rather than raised, so it cannot reach the handler's
        catch-all and be mistaken for a delivery nothing was announced for.
        """
        try:
            if status is JobStatus.COMPLETED:
                await mark_job_completed(session, job.job_key, result_id=result_id)
            else:
                await mark_job_failed(session, job.job_key, result_id=result_id)
        except Exception as exc:
            self.counters.retried += 1
            observability.record_failure(classify_failure(exc).code)
            logger.warning(
                "The ledger would not take a finished job (job_key=%s, status=%s, type=%s, "
                "code=%s): the message is left for redelivery",
                bounded(job.job_key),
                status,
                type(exc).__name__,
                classify_failure(exc).code,
            )
            return False
        return True

    async def _settle_publish_failure(
        self,
        message: Mapping[str, Any],
        job: JobMessage,
        exc: BaseException,
        *,
        duration_seconds: float | None = None,
    ) -> None:
        """A result that could not be sent is never acknowledged.

        Whatever its polarity, the failure came from the results channel, so a
        terminal result announcing it would take the same broken path. The
        message stays for redelivery; a permanent one (an over-large body) can
        never become sendable, and redrive carries it to the DLQ.

        This is the one place a publish failure is classified, whichever path it
        arrived by, so it is also the one place it is counted. The duration is
        passed by the caller that has one — the pipeline ran, and its time is the
        time of this attempt — and left out by the one that does not, because a
        failure being announced is not a stage this histogram measures.

        The record carries the publication stage like the successes around it,
        and that is not decoration: it is the only failure line a job can end on
        that has a stage at all, and it is what tells a reader of the child's
        structured log — ``tests/integration/test_worker_e2e.py`` waits for this
        state from outside the process — which refusal this is without reading
        the sentence. A marker built out of prose moves when the prose moves;
        the field is part of the closed set a log consumer already switches on.
        """
        failure = classify_failure(exc)
        observability.record_failure(failure.code, duration_seconds=duration_seconds)
        if failure.permanent:
            self.counters.refused += 1
        else:
            self.counters.retried += 1
        logger.error(
            "A result could not be published (job_key=%s, type=%s, code=%s): "
            "the message is left for redelivery",
            bounded(job.job_key),
            type(exc).__name__,
            failure.code,
            extra={STAGE_FIELD: "publication"},
        )
        await self._note_if_last_delivery(message, failure.code, job_key=job.job_key)

    def _new_publisher(self) -> SqsResultPublisher:
        """A publisher for exactly one job, so its ``MessageId`` is that job's.

        Created per job and read immediately after the publish it belongs to:
        one adapter shared between concurrent jobs would be a single field every
        send writes and every completion reads, and a row would end up holding
        whichever id was written last (R: the race Task 13's review measured).
        """
        return SqsResultPublisher(client=self._client, queue_url=self._results_queue_url)

    async def _delete(self, message: Mapping[str, Any]) -> None:
        """Acknowledge one message, or report that the queue would not take it.

        Only ever called once the job is settled, so a refusal costs one
        redelivery and nothing else: the ledger already says the job is done, and
        the next delivery is recognised as a duplicate and acknowledged. It is
        counted as deferred for redelivery, which is what leaving it
        unacknowledged means, and it does *not* reach the handler's catch-all —
        the job's result is published, so a delivery at the redrive limit that
        ends in the DLQ is not one nobody was told about.

        The call is against the job queue, so its refusal is classified as that
        queue's own (:func:`classify_job_queue_failure`) rather than as the
        results queue's: the two are separate channels and an operator alarms on
        them separately.
        """
        try:
            await self._client.delete_message(
                QueueUrl=self._queue_url, ReceiptHandle=message["ReceiptHandle"]
            )
        except Exception as exc:
            failure = classify_job_queue_failure(exc)
            self.counters.retried += 1
            observability.record_failure(failure.code)
            logger.warning(
                "A message could not be acknowledged (type=%s, code=%s): it will be "
                "redelivered and recognised as a duplicate",
                type(exc).__name__,
                failure.code,
            )

    async def _is_last_delivery(self, message: Mapping[str, Any]) -> bool:
        """Whether this delivery is the one redrive will not repeat.

        SQS delivers a message ``maxReceiveCount`` times and moves it to the DLQ
        instead of the next attempt, so the delivery whose count has reached the
        policy's maximum is the last one this service will ever see.
        """
        maximum = await self._redrive_max_receive_count()
        if maximum is None:
            return False
        count = _receive_count(message)
        return count is not None and count >= maximum

    async def _redrive_max_receive_count(self) -> int | None:
        """The queue's redrive ``maxReceiveCount``, read once, or ``None`` if it has none.

        The DLQ is infrastructure-owned, so the number lives on the queue rather
        than in this service's configuration. It is read once and kept: it
        changes when someone reconfigures the queue, not between messages, and an
        API call per job would be paid for a value that cannot have moved. A read
        that fails is not cached — the next failure tries again — and a read that
        answers with a policy this module cannot parse is treated as "no policy",
        never as a maximum of one: guessing downward would publish a terminal
        result on a delivery redrive was still going to repeat.

        The read is a call against the job queue like the acknowledgement, so a
        refusal is classified as that queue's own
        (:func:`classify_job_queue_failure`) rather than as the results queue's.
        """
        if self._redrive_resolved:
            return self._max_receive_count
        try:
            response = await self._client.get_queue_attributes(
                QueueUrl=self._queue_url, AttributeNames=["RedrivePolicy"]
            )
        except Exception as exc:
            failure = classify_job_queue_failure(exc)
            observability.record_failure(failure.code)
            logger.warning(
                "The job queue's redrive policy could not be read (type=%s, code=%s): "
                "the last delivery is unknown",
                type(exc).__name__,
                failure.code,
            )
            return None
        self._redrive_resolved = True
        self._max_receive_count = _max_receive_count(_attribute(response, "RedrivePolicy"))
        return self._max_receive_count

    async def _note_if_last_delivery(
        self, message: Mapping[str, Any], code: str, *, job_key: str | None = None
    ) -> None:
        """Count a DLQ event when nothing else is going to happen to this message."""
        if await self._is_last_delivery(message):
            self._note_dlq_event(message, code, job_key=job_key)

    def _note_dlq_event(
        self, message: Mapping[str, Any], code: str, *, job_key: str | None
    ) -> None:
        """Log the delivery that redrive is about to collect, and count it.

        This is the line an alarm is built on: the message is going to the DLQ
        with nothing published for it, which is the one outcome no other part of
        the system reports.
        """
        self.counters.dlq_events += 1
        logger.error(
            "A delivery at the redrive limit is going to the dead-letter queue "
            "(code=%s, receive_count=%s, job_key=%s)",
            code,
            _receive_count(message),
            bounded(job_key) if job_key is not None else "an unparsed message",
        )


def _staleness_window(visibility_timeout: float, received_at: float) -> float:
    """The window a claim is handed, measured from the receive rather than the claim.

    ``claim_job`` stamps the row when it runs and judges the next delivery's
    against the window it is given, and SQS measures that same window from the
    moment it *handed the message over* — earlier than the claim by everything in
    between: the parse, opening a session, and, in a batch wider than
    ``worker_concurrency``, the wait for a slot. Passing the whole visibility
    timeout therefore measures a later window than the one SQS enforces, and a
    claim written ``d`` after the receive still looks fresh at ``receive + T``.
    That is the exact instant SQS may redeliver the message, so the redelivery
    is refused as "someone else is on it" and spends one of the deliveries the
    redrive policy allows; at an even ``maxReceiveCount`` the last delivery is
    spent that way, no terminal result is ever published, and the DLQ alarm
    fires carrying a code that is not the failure.

    The measured gap is subtracted, rather than the window being widened by a
    margin, and the choice is about what the gap can be. It is not a constant:
    the wait for a concurrency slot is part of it, which in a batch of slow
    photos is seconds, so any constant small enough to be safe is one the gap
    can exceed — and one large enough to cover the worst case would keep a dead
    worker's claim alive far past the moment SQS redelivered its message. The
    gap measured here is the one that actually happened, taken from this
    process's monotonic clock, so it is a duration rather than an instant and
    cannot be skewed by a clock that disagrees with the database's; the
    comparison itself still happens in the SQL, between the row's ``received_at``
    and PostgreSQL's own ``now()``, which is what stops a worker from declaring
    another's fresh claim abandoned.

    Clamped at zero, because a gap longer than the window means SQS is already
    entitled to redeliver this message: such a claim protects nothing, and a
    negative window would say the same thing less clearly.
    """
    return max(0.0, visibility_timeout - (time.monotonic() - received_at))


def _correlation_of(job: JobMessage) -> tuple[str, str, str]:
    """The three values a job is known by, each bounded, in the order records name them.

    Returned together because every stage record repeats all three: an operator
    greps one of them, and a stage that reported only the key would be a stage
    whose records cannot be found from the event they belong to.
    """
    return bounded(job.event_id), bounded(job.photo_id), bounded(job.job_key)


def _reference(job: JobMessage) -> str:
    """The ``s3://bucket/key`` reference the storage adapter parses.

    The message carries the two parts separately so the allow-list can be applied
    to the message alone; joining them is this module's, and the adapter refuses
    anything with a scheme in either half — which the contract already checked —
    before it reaches storage.
    """
    return f"s3://{job.bucket}/{job.object_key}"


def _attribute(response: Any, name: str) -> Any:
    """One entry of a ``GetQueueAttributes`` response, or ``None``.

    A response is JSON from a service and is treated as such: anything that is
    not the shape it should be reads as absent rather than raising here.
    """
    if not isinstance(response, dict):
        return None
    attributes = response.get("Attributes")
    if not isinstance(attributes, dict):
        return None
    return attributes.get(name)


def _max_receive_count(policy: Any) -> int | None:
    """The redrive policy's maximum, or ``None`` when it is absent or unreadable.

    AWS renders ``maxReceiveCount`` as a string inside the policy's JSON and
    other tooling writes it as a number, so both are accepted; a policy that is
    not JSON, or a maximum that is not a positive integer, is no policy. The
    policy itself is server text and is never echoed — it carries a queue ARN,
    and a value this module merely failed to understand is not one to print.
    """
    if not isinstance(policy, str):
        return None
    try:
        parsed = json.loads(policy)
    except ValueError:
        return None
    if not isinstance(parsed, dict):
        return None
    value = parsed.get("maxReceiveCount")
    if isinstance(value, bool) or not isinstance(value, (int, str)):
        return None
    try:
        count = int(value)
    except ValueError:
        return None
    return count if count >= 1 else None


def _receive_count(message: Mapping[str, Any]) -> int | None:
    """How many times SQS has delivered this message, or ``None`` if it did not say.

    The attribute is requested on every receive; a count that is absent or
    unreadable is *unknown*, and unknown is not the last delivery. Guessing
    upward would publish a terminal result for a job redrive was still going to
    retry, which is the failure this whole rule exists to avoid.
    """
    attributes = message.get("Attributes")
    if not isinstance(attributes, dict):
        return None
    value = attributes.get(_RECEIVE_COUNT_ATTRIBUTE)
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, str):
        try:
            return int(value)
        except ValueError:
            return None
    return None


def _require_storable_job_key(job_key: str) -> None:
    """Refuse a key the ledger has no room for, before the database is asked.

    ``processed_jobs.job_key`` is a primary key, and PostgreSQL fits it into a
    btree entry — which is where an over-long key used to be found. The claim's
    insert failed, the handler saw a ``SQLAlchemyError`` and classified it as
    ``database_error``/transient: every delivery was repeated, the last one
    counted a DLQ event, the message reached the dead-letter queue with no
    ``failed`` result ever published for it, and the code pointed an operator at
    the database rather than at the key that caused it.

    Measuring the key here makes it the contract failure it is — the same
    "nothing can be published for this" situation as an unparsable body, reached
    through one this deployment can read but cannot store. Only the length is
    measured, and the number comes from the model
    (:data:`database.models.JOB_KEY_MAX_CHARS`), which is what the schema states
    and what the index can hold. The failure carries the length and the bound and
    never the key: the key is caller text, and the whole point of a bounded log
    line (``observability.bounded``) is that a long one does not reach it.
    """
    if len(job_key) > JOB_KEY_MAX_CHARS:
        raise JobKeyTooLongError(
            f"job_key is {len(job_key)} characters, over the {JOB_KEY_MAX_CHARS} "
            f"characters this deployment can key a job by"
        )
