"""The worker process: build the singletons once, then run the job loop until a signal.

This is the second process from the service's one image — ``docker-compose.yml``
runs the API from the image's own ``CMD`` and this file through ``command:
["python", "worker.py"]``. It serves no routes and answers no probe. What it has
instead of a web server is a log line when it is ready, an exit code when it is
not, and — because the numbers that say what it is *doing* live in this process
and nowhere else — a metrics port of its own. ``docs/readiness.md`` is the
contract for the first two, and says what the third is for.

**The metrics port is a scrape target, not a probe.** Every counter on the
consumer is bound in this process, so `GET /metrics` here reports what this
worker actually did; the API's endpoint, in a process that never consumes a
message, would report the same names as zeroes. It is started before the loop and
a port that will not bind does not stop the worker — see
:func:`_start_metrics_server` — because the photographs are the job and the
numbers are how the job is watched.

**The singletons are the API's, in the API's order, built here rather than
borrowed.** ``main``'s lifespan places a settings object, a database engine, a
session factory, the face engine and a storage adapter; this process needs the
same five and builds its own, because the lifespan is a FastAPI construct and
there is no application object here to hang state on. What is deliberately shared
is the *order*, and the reason for it: the model is initialized before anything
else can run. ``InferenceEngine.initialize()`` raises if dlib or its weights will
not load, and a worker that started anyway would poll a queue it cannot serve —
either acknowledging photos it never looked at, or failing every one of them into
the redrive path. So this process refuses to start at all: it logs the refusal
and returns a non-zero exit code *before* an SQS client, a database connection or
a session exists to consume anything with. The messages stay on the queue, where
a fixed worker finds them.

**A signal stops the loop; it does not abandon a job.** ``SIGTERM`` and
``SIGINT`` are both routed to the consumer's ``stop()``, which is a flag rather
than a cancellation: the batch in hand runs to completion, publishing its results
and acknowledging the messages whose results were published, and only then does
the loop return. That matters more than tidiness. A job dropped between receive
and publish is a message SQS will redeliver — but a job dropped between publish
and acknowledge is the window ``processed_jobs`` exists to cover, and a job
dropped while a photo is mid-inference is a delivery attempt spent for nothing.
The client is closed after the loop returns, never before, so the in-flight job's
publish and delete still have a queue to reach.

``Ctrl-C`` is therefore not a ``KeyboardInterrupt`` here: the loop installs the
handlers itself, so the interpreter's default is replaced by the same graceful
stop the supervisor's ``SIGTERM`` gets. Both are delivered onto the event loop by
``loop.add_signal_handler``, so nothing runs in a signal context.

**An unhandled receive failure ends the process rather than being retried
quietly.** ``JobConsumer.poll_once`` propagates a failure to reach the queue —
"a worker that cannot reach its queue is not working" — so this entrypoint logs
the failure's type (never its text: a botocore error renders the request it
failed, credentials included) and exits non-zero for a supervisor to restart.

Credentials are the same stance the rest of the service takes. SQS has no key
pair in the configuration: a deployment supplies one through botocore's standard
chain — a task role in the real one — and a local run through ``AWS_*``
variables. Object storage does have a configured pair, and ``S3Storage`` reads it
from the settings singleton this module imports, which is the one its environment
produced.
"""

from __future__ import annotations

import asyncio
import logging
import signal
from typing import TYPE_CHECKING

from prometheus_client import start_http_server

from config import config
from database.session import create_engine, create_session_factory
from indexer.inference import InferenceEngine, InferenceError
from indexer.sqs import JobConsumer
from observability import install_logging
from s3.storage import S3Storage
from sqs_client import create_sqs_client

if TYPE_CHECKING:
    from wsgiref.simple_server import WSGIServer

logger = logging.getLogger(__name__)


def _start_metrics_server() -> WSGIServer | None:
    """Serve this process's metrics on the configured port, or say why not.

    The worker is a scrape target of its own, and it has to be: the counters the
    consumer keeps — the dead-letter events among them, which is the line an
    alarm is built on — are bound in this process, so the API's endpoint reports
    the numbers of a process that never saw a job. ``start_http_server`` is the
    metrics client's own answer for a process with no web framework: one daemon
    thread, one handler, and the exposition on any path it is asked for. It
    serves nothing else and answers no probe, so the readiness contract this file
    documents is untouched.

    A port that will not bind is reported and the loop goes on. The photographs
    are the job; the numbers are how the job is watched, and refusing to start
    would trade an observability outage for a processing one. What makes that
    safe is that the failure is loud and that a scrape target which never comes
    up is the one thing an alert on ``up`` is for.

    Returns the server — ``None`` when it could not bind. The worker itself
    discards it: the daemon thread is started on a bound method of the server, so
    the socket outlives this frame without help, measured — the reference is
    dropped and collected and the port still answers ``/metrics``. What reads the
    return is the test that binds a real port here, which closes it again rather
    than leaving a listener open for whatever runs next.
    """
    port = config.worker_metrics_port
    try:
        server, _ = start_http_server(port)
    except OSError as exc:
        logger.critical(
            "The worker's metrics port could not be bound (port=%s, type=%s): the job "
            "loop starts without a scrape endpoint, and nothing here will report it",
            port,
            type(exc).__name__,
        )
        return None
    logger.info("worker metrics: /metrics is served on port %s", port)
    return server


def _install_signal_handlers(consumer: JobConsumer) -> None:
    """Route ``SIGTERM`` and ``SIGINT`` to ``consumer.stop()``.

    ``add_signal_handler`` delivers both onto the running loop, so the callback
    is a task step rather than a signal context: it sets the consumer's stopping
    flag and returns. Setting the flag is the whole of the shutdown — no job is
    cancelled, so the batch in hand finishes, and the loop leaves once it has.
    """
    loop = asyncio.get_running_loop()
    for number in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(number, consumer.stop)


async def main() -> int:
    """Run the job loop until a signal stops it, and return the process's exit code.

    ``0`` for a stop that ran to completion, ``1`` for a refusal to start or a
    failure of the loop itself. The model is loaded first and the queue client is
    not built until it has loaded; see the module docstring for why that order is
    the point of this file.

    Logging and the metrics port come before all of it, so that a process which
    then refuses to start refuses in the service's own format, and so that the
    port is listening for as long as the process exists rather than only once a
    job has been consumed.

    **Nothing escapes this function as a traceback.** The loop has its own
    handler, because "the queue keeps the messages" is the sentence an operator
    needs there and it is not true of every failure; everything else — a
    credential chain with no credentials, a client that would not construct, a
    session factory, a database that would not dispose — lands on the boundary at
    the end of this function, which reports the failure's *type* and exits. A
    traceback is not an acceptable last word for this process: a botocore error
    renders the request it failed, and for a signing failure that request is the
    string that was signed, credential scope included — the leak this service
    already fixed once in the storage adapter. ``CancelledError`` is not caught,
    here or anywhere else in this service: it derives from ``BaseException``, so
    ``except Exception`` leaves it alone, and a cancellation is a shutdown rather
    than a fault.
    """
    # This process has no framework to inherit a logging setup from, so it
    # installs the service's own. The format and the level are `observability`'s;
    # all that is chosen here is to use them.
    install_logging(config.log_level)
    _start_metrics_server()
    try:
        return await _serve_jobs()
    except Exception as exc:
        logger.critical(
            "The worker stopped on a failure it never anticipated (type=%s): it exits "
            "non-zero rather than continuing with a collaborator it cannot use",
            type(exc).__name__,
        )
        return 1


async def _serve_jobs() -> int:
    """Build what the loop needs, run it, and dispose of it: ``main``'s body.

    Split out so that the failure modes which have no handler of their own land
    on one: this function may raise anything, and :func:`main` reports it by type
    and exits. Nothing here catches what it cannot name.
    """
    engine = InferenceEngine(
        detection_model=config.face_detection_model, num_jitters=config.num_jitters
    )
    try:
        engine.initialize()
    except InferenceError as exc:
        # The type and never the text: `InferenceError` wraps whatever the import
        # or dlib raised, and the only thing a reader acts on is that it failed.
        logger.critical(
            "The worker cannot start: the face model did not load (type=%s). "
            "Nothing has been taken from the queue.",
            type(exc).__name__,
        )
        return 1

    logger.info(
        "worker ready: the face model is loaded (detection=%s, jitters=%s)",
        config.face_detection_model,
        config.num_jitters,
    )

    database = create_engine(config.postgres_dsn.unicode_string())
    # The byte cap is the deployment's ``MAX_IMAGE_SIZE_MB``, the same setting
    # the API's upload is bounded by — an object past it is a terminal failure,
    # so a worker that carried a literal of its own would refuse photos this
    # deployment had said were acceptable. Held here rather than built inline
    # below because the loop's end is what closes it.
    storage = S3Storage(max_size_bytes=config.max_image_size_bytes)
    try:
        # The same client the API builds, from the same place: a worker pointed
        # somewhere else than the process enqueuing its jobs is a scan nobody
        # ever answers, and nothing else would say so.
        async with create_sqs_client(config, long_poll=True) as client:
            consumer = JobConsumer(
                client=client,
                settings=config,
                storage=storage,
                engine=engine,
                session_factory=create_session_factory(database),
            )
            _install_signal_handlers(consumer)
            try:
                await consumer.run()
            except Exception as exc:
                logger.critical(
                    "The job loop stopped on a failure it did not handle (type=%s). "
                    "Messages stay on the queue for redelivery.",
                    type(exc).__name__,
                )
                return 1
    finally:
        # Disposed after the loop, never before: the last job's session is the
        # loop's, and the SQS client above closes with its block for the same
        # reason. The storage adapter's own client is this process's for as long
        # as the loop runs, so it is released here beside the database's pool —
        # an adapter that opened a connection pool and left it to the
        # interpreter would be relying on the exit to do its cleanup.
        #
        # The two are nested rather than sequenced, because one release failing
        # must not skip the other: unsequenced, a client that would not close
        # left the connection pool open too, and the failure reached ``main``
        # looking like the job loop's — a CRITICAL and an exit 1 for a shutdown
        # that had already done its work. Nested, the pool is released either
        # way and the close failure is still what propagates, so it is reported
        # as itself.
        try:
            await storage.aclose()
        finally:
            await database.dispose()

    logger.info("worker stopped: the batch in hand finished")
    return 0


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))
