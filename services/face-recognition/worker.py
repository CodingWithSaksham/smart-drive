"""The worker process: build the singletons once, then run the job loop until a signal.

This is the second process from the service's one image — ``docker-compose.yml``
runs the API from the image's own ``CMD`` and this file through ``command:
["python", "worker.py"]``. It serves nothing: no port, no probes, no routes. What
it has instead of an HTTP server is a log line when it is ready and an exit code
when it is not, and ``docs/readiness.md`` is the contract for both.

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

import aiobotocore.session

from config import config
from database.session import create_engine, create_session_factory
from indexer.inference import InferenceEngine, InferenceError
from indexer.sqs import JobConsumer
from s3.storage import S3Storage

logger = logging.getLogger(__name__)


def _configure_logging(level: str) -> None:
    """Send this process's records to stderr at ``level``.

    Configured here because nothing else does it: the API inherits uvicorn's
    logging setup, and this process has no framework to inherit one from. A
    worker that logged nothing would be a process whose only visible failure mode
    is its exit code.
    """
    logging.basicConfig(
        level=level.upper(),
        format="%(asctime)s %(levelname)s %(name)s %(message)s",
    )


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
    """
    _configure_logging(config.log_level)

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
    aws_session = aiobotocore.session.get_session()
    try:
        async with aws_session.create_client(
            "sqs",
            region_name=config.sqs_region,
            endpoint_url=str(config.sqs_endpoint_url) if config.sqs_endpoint_url else None,
        ) as client:
            consumer = JobConsumer(
                client=client,
                settings=config,
                storage=S3Storage(),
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
        # loop's, and the client above closes with its block for the same reason.
        await database.dispose()

    logger.info("worker stopped: the batch in hand finished")
    return 0


if __name__ == "__main__":
    raise SystemExit(asyncio.run(main()))
