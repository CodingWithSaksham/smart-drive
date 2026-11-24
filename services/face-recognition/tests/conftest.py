"""Session-wide test environment.

``config.Config()`` is constructed while ``config`` is imported and validates
every required setting, so these variables must exist before the first test
module imports the service. They are written here, once, instead of being
mutated per test module — a module that set only some of them failed at
collection time and took the whole session with it.

Values match the services in ``docker-compose.test.yml`` and the ones
``tests/unit/s3/test_storage.py`` asserts on. They overwrite whatever the ambient
shell has, so a test run does not depend on the developer's environment.

Besides the environment, this module is where a helper that more than one test
module would otherwise copy lives: the migration steps
(:func:`build_schema_from_scratch`, :func:`upgrade_to_head`), the three SQS calls
every integration module makes (:func:`create_queue`, :func:`queue_depth`,
:func:`drain_queue` — near-identical copies of which had accumulated in four of
them), the queue client a registration is handed (:class:`StubScanRequester`),
and the child process that answers what importing the API installs.
Modules reach them with ``from conftest import ...``, the precedent the migration
steps already set.
"""

import functools
import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any
from uuid import UUID

import pytest

_TEST_DATABASE = "smartdrive"
_BASE_DSN = f"postgresql+psycopg://smartdrive:smartdrive@localhost:5432/{_TEST_DATABASE}"


def _dsn(database: str) -> str:
    """The pinned DSN with its database name replaced."""
    return f"{_BASE_DSN.rsplit('/', 1)[0]}/{database}"


# ── Under xdist, one database per worker ──────────────────────────────────────
#
# The integration modules own the database they run against: five of them drop
# the public schema and rebuild it in a module-scoped fixture, and three
# TRUNCATE the tables outright. That is a legitimate way to write a suite, but
# it is exclusive ownership — and `-n auto` hands the same database to every
# worker at once. Measured, that produced 34
# `duplicate key ... pg_type_typname_nsp_index` violations as workers raced to
# create `alembic_version`, and a `TRUNCATE` against a table another worker had
# just dropped.
#
# So each worker gets its own database. xdist sets `PYTEST_XDIST_WORKER` in the
# worker process before this file is imported (xdist's `remote.py` sets it
# above the point where the worker's config — and so this conftest — is built),
# and every consumer reads the DSN from the environment as it imports `config`,
# so rewriting it here reaches all of them: the alembic helpers below, the
# suites' own engines, the app `test_signup.py` drives, and the `worker.py`
# subprocess (whose environment `_worker_env` copies from this process).
# Without xdist the name is the base one and nothing changes.
#
# The databases are cheap and disposable — measured: 20 ms to create, 176 ms to
# migrate, 8.2 MB — and the suite's fixtures rebuild their schema anyway. Two
# concurrent runs against one server would collide on `gw0`; that is not
# supported, and not the shape either environment has (CI runs one job per
# server, a developer runs one suite).
_XDIST_WORKER = os.environ.get("PYTEST_XDIST_WORKER")
_WORKER_DATABASE = f"{_TEST_DATABASE}_{_XDIST_WORKER}" if _XDIST_WORKER else None

_TEST_ENV = {
    # PostgreSQL (psycopg 3 drives the async engine; the database lives in
    # docker-compose.test.yml). Under xdist this names the worker's own
    # database instead — see above.
    "POSTGRES_DSN": _dsn(_WORKER_DATABASE) if _WORKER_DATABASE else _BASE_DSN,
    # Face matching has no defaults: the tests decide the tolerance explicitly.
    # Both tolerances are pinned — the forward one and the retroactive scan's,
    # which is its own setting because the reverse direction needs its own
    # calibration. The value here is a starting point for the tests that do not
    # care about it; the suites that do pass their own through `model_copy`.
    "MATCH_MAX_DISTANCE": "0.6",
    "MATCH_NEIGHBOURS": "5",
    "RETROACTIVE_MAX_DISTANCE": "0.6",
    # SQS
    "SQS_JOB_QUEUE_URL": "http://localhost:4566/000000000000/job-queue",
    "SQS_RESULTS_QUEUE_URL": "http://localhost:4566/000000000000/results-queue",
    "SQS_ENDPOINT_URL": "http://localhost:4566",
    # Both are pinned to the service's own defaults, and the visibility timeout
    # is pinned for a reason beyond isolation: `test_pipeline.py` waits out
    # `sqs_visibility_timeout_seconds + 15` when a run leaves a probe message
    # in flight, so an exported 900 turns that cleanup into a fifteen-minute
    # sleep inside a CI job that is given thirty minutes in total. A suite whose
    # runtime an ambient value can change is not isolated, whatever its docstring
    # says.
    "SQS_WAIT_TIME_SECONDS": "20",
    "SQS_VISIBILITY_TIMEOUT_SECONDS": "60",
    # Object storage. Endpoint, region and credentials are Backblaze B2 shaped
    # so the storage tests exercise the production client configuration.
    "B2_ENDPOINT_URL": "https://s3.us-west-004.backblazeb2.com",
    "B2_REGION": "us-west-004",
    "B2_ACCESS_KEY_ID": "test-key-id",
    "B2_SECRET_ACCESS_KEY": "test-application-key",
    "S3_ALLOWED_BUCKETS": '["my-bucket"]',
    # Auth. AUTH_ENABLED is pinned to the value the service ships with: it is a
    # dev bypass a developer may well have exported while running the service,
    # and every token test asserts on a verifier that is switched on.
    # JWT_AUDIENCE is pinned for the same reason, and to the same value it ships
    # with: a developer who exported one while running the service against a
    # different audience would otherwise decide — from their shell — whether a
    # token carrying auth-service's own `aud` is accepted.
    "JWKS_URL": "http://test/jwks",
    "JWT_AUDIENCE": "smartdrive",
    "AUTH_ENABLED": "true",
}

os.environ.update(_TEST_ENV)


@pytest.fixture(scope="session", autouse=True)
def _worker_database(request: pytest.FixtureRequest) -> None:
    """This worker's database, ensured before anything connects to it.

    Session-scoped, so it is set up before every module-scoped fixture — a
    precondition, not a repair: ``build_schema_from_scratch`` and
    ``upgrade_to_head`` below both connect to a database that has to exist
    already. A worker whose share of the run holds no integration test returns
    without connecting, so a `unit` run still opens nothing.
    """
    if _WORKER_DATABASE is None:
        return
    if not any(item.get_closest_marker("integration") for item in request.session.items):
        return
    _create_database(_WORKER_DATABASE)


def _create_database(name: str) -> None:
    """``name``, created against the base database if it is not there yet.

    ``AUTOCOMMIT`` because ``CREATE DATABASE`` cannot run inside a transaction
    block, and the base DSN because a database that does not exist yet is not
    one to connect to. The name is built from the pinned prefix and xdist's own
    worker id, and quoted as an identifier — it is never user input.
    """
    from sqlalchemy import create_engine, text

    admin = create_engine(_BASE_DSN, isolation_level="AUTOCOMMIT")
    try:
        with admin.connect() as connection:
            exists = connection.execute(
                text("SELECT 1 FROM pg_database WHERE datname = :name"), {"name": name}
            ).scalar()
            if not exists:
                connection.execute(text(f'CREATE DATABASE "{name}"'))
    finally:
        admin.dispose()


def build_schema_from_scratch() -> None:
    """Drop the public schema and build it back from the migration, at head.

    Six integration modules carried their own copy of this sequence — point
    alembic at ``alembic.ini``, upgrade to head — four of them with the drop and
    the recreate in front of it, and the copies had already begun to diverge:
    two need the upgrade alone, because they run against a database other suites
    use and must not empty it. What stays in each module is the *fixture*,
    because their scopes differ and a module-scoped fixture cannot move to a
    shared conftest without changing when it runs; what moves here are the two
    bodies, so the drop-and-rebuild and the upgrade-alone are each written once.

    Imports the service inside the function rather than at this module's top,
    because ``config`` validates every required setting as it is imported and
    this file is what puts those settings in the environment first — and because
    a `unit` run should not pay for alembic and sqlalchemy at collection.
    """
    from sqlalchemy import create_engine as create_sync_engine
    from sqlalchemy import text

    from config import config

    engine = create_sync_engine(str(config.postgres_dsn))
    with engine.begin() as connection:
        connection.execute(text("DROP SCHEMA public CASCADE"))
        connection.execute(text("CREATE SCHEMA public"))
    engine.dispose()

    upgrade_to_head()


def upgrade_to_head() -> None:
    """Run the migration to head against the configured database."""
    from alembic import command
    from alembic.config import Config as AlembicConfig

    here = Path(__file__).resolve().parents[1]
    alembic_config = AlembicConfig(str(here / "alembic.ini"))
    alembic_config.set_main_option("script_location", str(here / "migrations"))
    command.upgrade(alembic_config, "head")


# ── The queue, driven from outside, as every integration module drives it ─────


async def create_queue(sqs: Any, name: str, *, attributes: dict[str, str] | None = None) -> str:
    """``name``'s URL, creating the queue with ``attributes`` if any were given."""
    return (await sqs.create_queue(QueueName=name, Attributes=attributes or {}))["QueueUrl"]


async def queue_depth(sqs: Any, queue: str) -> tuple[int, int]:
    """``(visible, invisible)`` — the queue's own count of what is waiting.

    The two counts together are how a message's state is read from outside the
    process that handles it: a message that has been received and not deleted is
    invisible, and one that has been deleted is in neither count.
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


async def drain_queue(sqs: Any, queue: str, **kwargs: Any) -> list[dict[str, Any]]:
    """Everything currently visible on ``queue``, read and taken off it.

    ``**kwargs`` are handed to ``receive_message``: the pipeline suite passes
    ``VisibilityTimeout=0`` for a read that does not hide what it read from a
    worker that is still polling.

    No system attributes are asked for. What the callers read off these messages
    is their body and their id, and a DLQ copy's receive count starts fresh
    anyway — it would say nothing about how many times the source queue
    delivered the message.
    """
    response = await sqs.receive_message(
        QueueUrl=queue, MaxNumberOfMessages=10, WaitTimeSeconds=0, **kwargs
    )
    return response.get("Messages", [])


# ── The queue client a registration is handed, for tests with no queue ────────


class StubScanRequester:
    """The app's queue client, reduced to the one call a registration makes.

    Six modules drove a registration and only one of them had a queue, so each
    carried its own copy of this. What all of them need is the same two things:
    the call answers without a send — nothing outside
    ``tests/integration/test_signup.py`` reads a scan request back, and a real
    client would want a credential chain and an endpoint none of them has — and
    the users it was asked about are recorded, which is how "the registration
    asked for *this* user's scan" is checkable at all. ``failure`` is a queue
    that will not take the message, for the paths that assert what a send that
    fails leaves behind.

    The one module still carrying its own is ``tests/unit/api/test_signup.py``,
    whose stub is given the repository write and records whether the vector had
    been committed by the time the scan was asked for — an ordering claim this
    client has no way to express, and one that belongs with that module's
    tests rather than here.
    """

    def __init__(self, failure: Exception | None = None) -> None:
        self.failure = failure
        self.user_ids: list[UUID] = []

    async def __call__(self, user_id: UUID) -> None:
        self.user_ids.append(user_id)
        if self.failure is not None:
            raise self.failure


# ── What importing the API installs, measured where it can be ─────────────────

# The record the child below writes: the logger it is written on and its
# message. Named once and read by both sides, so the line a test asserts on and
# the call that produced it cannot drift apart.
API_IMPORT_PROBE_LOGGER = "the.imported.api"
API_IMPORT_PROBE_MESSAGE = "a record written after nothing but importing the API"


@functools.cache
def record_from_a_freshly_imported_api() -> dict[str, Any]:
    """One record, written by a process whose only setup was ``import main``.

    **A child interpreter, because the running one cannot answer this about
    itself.** The service's handler is a singleton and it lives on the root
    logger, so in a test session a handler is there whatever ``main``'s own
    import did: any earlier test that called ``install_logging``, ran the API's
    lifespan or ran ``worker.main`` has already put it there. Measured, that is
    not hypothetical — with the module-level installation in ``main.py`` deleted,
    the whole unit suite still passed, and only ``test_observability.py`` run on
    its own caught it, which made the guard a statement about test ordering
    rather than about the call. A fresh interpreter has no earlier test to
    borrow a sink from, so what it writes went through a handler that importing
    ``main`` installed and nothing else put there.

    The child *writes a record* rather than reporting its handler list, because
    what a startup failure needs is a working sink and not a registry entry: a
    handler that is installed and renders nothing is not the thing a reader of
    ``main.py`` is promised. With nothing installed the interpreter's own
    fallback writes the bare message to stderr, so the parse below fails on the
    line it could not parse.

    ``lru_cache`` because the answer cannot change while the source does not, so a
    second ask reuses the interpreter this one spawned. The import is cheap: the
    model is loaded by ``initialize``, which only the lifespan calls.
    """
    code = (
        "import logging\n"
        "import main\n"  # the import is the subject
        f"logging.getLogger({API_IMPORT_PROBE_LOGGER!r}).warning({API_IMPORT_PROBE_MESSAGE!r})\n"
    )
    result = subprocess.run(
        [sys.executable, "-c", code],
        capture_output=True,
        text=True,
        cwd=str(Path(__file__).resolve().parents[1]),
        # Deliberately not ``check=True``. A child that never reached the import
        # at all — ``main`` that will not load, a setting the environment
        # refuses, an interpreter that could not start — exits non-zero with the
        # diagnosis on stderr, and ``check`` raises before either branch below
        # can report it: ``CalledProcessError`` names the command and the status
        # and drops the stderr it captured, which is the only part that says
        # what happened. Both failures are stated here instead, and both quote
        # the child.
        check=False,
    )
    if result.returncode != 0:
        raise AssertionError(
            "a process that only imported the API exited "
            f"{result.returncode} instead of writing a record; its stderr was {result.stderr!r}"
        )
    lines = [line for line in result.stderr.splitlines() if line.strip()]
    try:
        return json.loads(lines[-1])
    except (IndexError, json.JSONDecodeError) as exc:
        raise AssertionError(
            "a process that only imported the API wrote no record through the service's "
            f"formatter; its stderr was {result.stderr!r}"
        ) from exc
