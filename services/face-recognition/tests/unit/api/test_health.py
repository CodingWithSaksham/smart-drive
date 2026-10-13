"""Unit tests for the two probes ``main`` serves: liveness and readiness.

They answer opposite questions, and the difference is the whole point.
``/healthz`` is liveness: the process is running, so the orchestrator lets it
live — and it therefore reaches *nothing*, because a liveness probe that fails
on a dependency has a supervisor kill a process that was merely waiting for
that dependency. ``/ready`` is readiness: every dependency it names can
actually be used right now, so a load balancer may send it a request — and it
therefore answers 503 until they can, and never caches a verdict.

Meanwhile neither body may carry anything a caller has no business reading: no
connection string, no credential, no word about the model beyond whether it is
loaded. The failure that produced a 503 is the place that leaks all three — an
exception's own text names the host, the user and sometimes the password — so
the tests here fail the destination that carries the DSN *inside* the error.

The app under test is ``main.app`` itself, so the middleware, the included
routers and the ``app.state`` names the providers read are what a probe
actually meets. The lifespan is never run (a ``TestClient`` built outside its
context manager does not run it, and running it would import dlib and open a
database engine), so the fixtures fill ``app.state`` with the doubles a probe
needs, exactly as ``tests/unit/api/test_main.py`` does.
"""

from __future__ import annotations

import asyncio
import contextlib
import importlib.util
import logging
import socket
import sys
import time
import types
from pathlib import Path
from typing import TYPE_CHECKING, Any

import httpx2 as httpx
import pytest
from fastapi.testclient import TestClient
from pydantic import ValidationError
from sqlalchemy.exc import OperationalError

import config as config_module
import main
from auth.middleware import UNAUTHENTICATED_PATHS
from config import config
from database.session import CONNECT_TIMEOUT_SECONDS, create_engine
from indexer.inference import InferenceEngine

if TYPE_CHECKING:
    from fastapi import FastAPI

pytestmark = pytest.mark.unit

_HEALTHZ = "/healthz"
_READY = "/ready"
_REGISTER = "/faces/register"

# The one statement readiness may send: it proves the server is answering *and*
# that it is a database this service can write embeddings to. Spelled out here
# rather than imported from the probe, so that weakening the probe back to "is
# something listening?" fails these tests instead of agreeing with them.
_VECTOR_CHECK = "SELECT 1 FROM pg_extension WHERE extname = 'vector'"

# A DSN a real deployment would hold, password and all, used as the text an
# exception from the database carries: whatever renders the failure must not be
# the response.
_SECRET_DSN = "postgresql+psycopg://smartdrive:hunter2@db.internal:5432/smartdrive"  # noqa: S105

# What no probe body may contain: the pieces of a connection string, and the
# words that would say which model is in use and which library runs it.
_SECRETS = (
    _SECRET_DSN,
    "hunter2",
    "db.internal",
    "5432",
    "dlib",
    "face_recognition",
    "resnet",
)


# ── Doubles ───────────────────────────────────────────────────────────────────


class Touched(BaseException):
    """Raised when a probe reaches for a dependency it must not touch.

    A ``BaseException`` and not an ``Exception``, deliberately: a readiness
    probe that reached for the database would catch the failure, report "not
    ready" and answer 200 to a liveness request — turning a violation into a
    pass. This is the one exception ``except Exception`` cannot swallow.
    """


class Untouchable:
    """A singleton that fails the test the moment a probe reaches for it.

    Set in ``app.state`` where the lifespan puts the engine and the face engine.
    A liveness probe that reads either — to report on it, to warm it, to check
    it — raises through the request instead of answering 200, which is the only
    way "reaches nothing" can be asserted rather than asserted about.
    """

    def __getattr__(self, attribute: str) -> Any:
        raise Touched(f"a liveness probe reached for {attribute!r}")


class RecordingEngine:
    """The async engine, reduced to the one round-trip a readiness probe makes.

    ``connect_failure`` is where an unreachable host dies and ``execute_failure``
    is where a host that answers and then refuses the statement dies; both are
    "not ready" and neither may escape as an exception of the probe's own.
    ``extension_installed`` is what a *usable* database answers with: a host
    that pings back without the ``vector`` extension is reachable and useless,
    and telling those apart is what this double exists for. ``statements`` is
    what makes a probe that never asks the database — one that reports readiness
    from the presence of an object — fail here.
    """

    def __init__(
        self,
        *,
        connect_failure: Exception | None = None,
        execute_failure: Exception | None = None,
        extension_installed: bool = True,
    ) -> None:
        self.connect_failure = connect_failure
        self.execute_failure = execute_failure
        self.extension_installed = extension_installed
        self.statements: list[str] = []

    def connect(self) -> _RecordingConnection:
        if self.connect_failure is not None:
            raise self.connect_failure
        return _RecordingConnection(self)


class _RecordingResult:
    """What ``execute`` hands back: one row when the extension was found."""

    def __init__(self, found: bool) -> None:
        self._found = found

    def scalar(self) -> int | None:
        return 1 if self._found else None


class _RecordingConnection:
    """One connection's lifetime, as ``async with engine.connect()`` uses it."""

    def __init__(self, engine: RecordingEngine) -> None:
        self._engine = engine

    async def __aenter__(self) -> _RecordingConnection:
        return self

    async def __aexit__(self, *exc_info: Any) -> bool:
        return False

    async def execute(self, statement: Any) -> _RecordingResult:
        self._engine.statements.append(str(statement))
        if self._engine.execute_failure is not None:
            raise self._engine.execute_failure
        return _RecordingResult(self._engine.extension_installed)


def _initialized(engine: InferenceEngine, monkeypatch: pytest.MonkeyPatch) -> None:
    """Make a real engine's ``initialize()`` succeed without importing dlib.

    The engine under test is the real one — a stub would let a rename of
    ``is_initialized`` pass unnoticed — and only the library it imports is
    faked, with a detector that finds nothing in the probe image.
    """
    library = types.ModuleType("face_recognition")
    library.face_locations = lambda _image, model: []
    monkeypatch.setitem(sys.modules, "face_recognition", library)
    engine.initialize()
    assert engine.is_initialized is True  # the positive control the 200 rests on


# ── Fixtures ──────────────────────────────────────────────────────────────────


@pytest.fixture
def app() -> FastAPI:
    """``main.app`` with the one ``app.state`` entry every request reads.

    Deliberately without a JWKS provider: the probes are exempt by path, so the
    gate must answer them before it reaches for one, and a request that got
    past the path check would fail on the missing attribute rather than pass.
    """
    main.app.state.config = config
    return main.app


@pytest.fixture
def client(app: FastAPI) -> TestClient:
    """A client that does not run the lifespan — see the module docstring."""
    return TestClient(app)


# ── Liveness ──────────────────────────────────────────────────────────────────


def test_healthz_answers_200_without_a_token(client: TestClient) -> None:
    response = client.get(_HEALTHZ)

    assert response.status_code == 200
    # Exact, not a subset: a body may not carry a check, a version or a
    # dependency's state, because nothing here looked at one.
    assert response.json() == {"status": "ok"}


def test_healthz_reaches_no_dependency(client: TestClient, app: FastAPI) -> None:
    """The liveness probe answers with every dependency replaced by a trap.

    A database that is down and a model that never loaded are both states in
    which this process is still alive, so each is stood in for by a double that
    fails the test if it is touched at all.

    Object storage is not one of them, and this line used to trap it: the
    lifespan built an ``app.state.storage`` no probe — and no route, and no
    provider — ever read, so a trap on it could not fire. It is gone with the
    entry it trapped.
    """
    app.state.engine = Untouchable()
    app.state.face_engine = Untouchable()

    response = client.get(_HEALTHZ)

    assert response.status_code == 200
    assert response.json() == {"status": "ok"}


# ── Readiness ─────────────────────────────────────────────────────────────────


def test_ready_is_503_while_the_model_is_unloaded(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The real engine, constructed and never initialized: exactly the state a
    process is in between accepting connections and finishing startup.

    ``initialize`` is spied on rather than stubbed out, so this also fails if a
    probe ever loads the model itself — which is the lifespan's job, and would
    turn a readiness probe into the slowest thing in the deployment.
    """
    engine = InferenceEngine()
    loads: list[object] = []
    monkeypatch.setattr(engine, "initialize", lambda: loads.append(engine))
    app.state.face_engine = engine
    app.state.engine = RecordingEngine()

    response = client.get(_READY)

    assert engine.is_initialized is False
    assert loads == []
    assert response.status_code == 503
    assert response.json() == {
        "status": "unavailable",
        "checks": {"model": False, "database": True},
    }


def test_ready_is_200_once_the_model_has_initialized(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    app.state.face_engine = engine
    app.state.engine = RecordingEngine()

    response = client.get(_READY)

    assert response.status_code == 200
    assert response.json() == {"status": "ok", "checks": {"model": True, "database": True}}


@pytest.mark.parametrize(
    ("connect_failure", "execute_failure", "statements"),
    [
        pytest.param(
            OperationalError("connect", None, Exception("connection refused")),
            None,
            [],
            id="connect",
        ),
        pytest.param(
            None,
            OperationalError(_VECTOR_CHECK, None, Exception("statement refused")),
            [_VECTOR_CHECK],
            id="execute",
        ),
    ],
)
def test_ready_is_503_when_the_database_cannot_be_used(
    client: TestClient,
    app: FastAPI,
    monkeypatch: pytest.MonkeyPatch,
    connect_failure: Exception | None,
    execute_failure: Exception | None,
    statements: list[str],
) -> None:
    """Unreachable where it starts and unusable where it runs are one answer.

    Only one of the two failures is set per case, and the statements actually
    reached are asserted: setting both would have the connection fail first and
    leave the statement-level case proving nothing.
    """
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    failing = RecordingEngine(connect_failure=connect_failure, execute_failure=execute_failure)
    app.state.face_engine = engine
    app.state.engine = failing

    response = client.get(_READY)

    assert failing.statements == statements
    assert response.status_code == 503
    assert response.json() == {
        "status": "unavailable",
        "checks": {"model": True, "database": False},
    }


def test_ready_asks_the_database_rather_than_assuming_it(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A probe that never round-trips is not a readiness probe.

    The engine is present and healthy, so this passes for either
    implementation; what it pins is that readiness came from an answer the
    server gave, which is the only thing an unreachable host changes.
    """
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    database = RecordingEngine()
    app.state.face_engine = engine
    app.state.engine = database

    response = client.get(_READY)

    assert response.status_code == 200
    assert database.statements == [_VECTOR_CHECK]


def test_ready_refuses_a_database_without_the_vector_extension(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A database that answers is not yet a database this service can use.

    The deployment shares networks with services whose own postgres carries the
    same user, password and database name, so a hostname can resolve to an
    instance that answers every ping and has no ``vector`` type — reachable,
    ready-looking, and unable to accept a single embedding. Readiness has to
    tell those apart, which is why the probe asks for the extension instead of
    for a heartbeat.
    """
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    database = RecordingEngine(extension_installed=False)
    app.state.face_engine = engine
    app.state.engine = database

    response = client.get(_READY)

    assert database.statements == [_VECTOR_CHECK]
    assert response.status_code == 503
    assert response.json() == {
        "status": "unavailable",
        "checks": {"model": True, "database": False},
    }


def test_ready_reports_every_failed_check_rather_than_the_first(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Both checks are run and both are reported.

    A probe that returned at the first failure would report one broken
    dependency at a time, and an operator fixing them by hand would see the
    process stay 503 with a different story on each request.
    """
    app.state.face_engine = InferenceEngine()  # never initialized
    app.state.engine = RecordingEngine(
        connect_failure=OperationalError("connect", None, Exception())
    )

    response = client.get(_READY)

    assert response.status_code == 503
    assert response.json() == {
        "status": "unavailable",
        "checks": {"model": False, "database": False},
    }


def test_ready_probes_again_on_every_request(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """No verdict is cached: a recovered dependency must be reported ready.

    A cached 503 is the failure that outlives its cause — the process is well
    and stays out of the load balancer's rotation until it restarts.
    """
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    database = RecordingEngine(connect_failure=OperationalError("connect", None, Exception()))
    app.state.face_engine = engine
    app.state.engine = database

    assert client.get(_READY).status_code == 503
    database.connect_failure = None
    assert client.get(_READY).status_code == 200


# How long this test waits before declaring that the probe never gave up. Only a
# backstop: what is supposed to end the wait is the engine's own ceiling, and the
# assertion below names it. Set wide enough that a pass cannot be this number.
_HANG_BOUND_SECONDS = 8.0


async def test_ready_gives_up_on_a_host_that_accepts_and_never_speaks(
    app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """A database that never answers must become a 503, not silence.

    "Unreachable" has two shapes, and only one of them fails fast. A refused
    connection raises immediately; a host that completes the handshake and then
    says nothing — a wedged server, a dropped-packet network, a black-holed
    address — leaves libpq waiting indefinitely unless it was told otherwise.
    Then the probe produces no answer at all, which a load balancer cannot tell
    apart from a dead listener, and the endpoint that exists to take this
    process out of rotation is itself the thing that stops answering.

    The engine here is the real one ``database.session.create_engine`` builds,
    so the ceiling that ends the wait is the service's own; the listener is a
    real socket with nothing behind it, because the kernel completes the
    handshake from the backlog — the client connects, sends its startup packet
    and waits for a reply no process will ever send.
    """
    listener = socket.socket()
    listener.bind(("127.0.0.1", 0))
    listener.listen(1)
    engine = create_engine(
        f"postgresql+psycopg://probe:probe@127.0.0.1:{listener.getsockname()[1]}/probe"
    )
    face_engine = InferenceEngine()
    _initialized(face_engine, monkeypatch)
    app.state.face_engine = face_engine
    app.state.engine = engine

    started = time.monotonic()
    try:
        transport = httpx.ASGITransport(app=app, raise_app_exceptions=False)
        async with httpx.AsyncClient(transport=transport, base_url="http://probe") as probe:
            try:
                response = await asyncio.wait_for(probe.get(_READY), _HANG_BOUND_SECONDS)
            except TimeoutError:
                pytest.fail(
                    f"the probe had not answered after {_HANG_BOUND_SECONDS}s: a host that "
                    f"never speaks has to become a 503, because a probe that does not answer "
                    f"is worse for a load balancer than one that says it is not ready"
                )
    finally:
        listener.close()
        with contextlib.suppress(TimeoutError):
            await asyncio.wait_for(engine.dispose(), 5)

    elapsed = time.monotonic() - started
    assert response.status_code == 503
    assert response.json() == {
        "status": "unavailable",
        "checks": {"model": True, "database": False},
    }
    # The engine's ceiling ended this, not the wait_for above: a probe that
    # answered for some other reason (or was cut off by the backstop) would not
    # have got this far, and a ceiling that drifted far above the constant
    # would fail here.
    assert elapsed < CONNECT_TIMEOUT_SECONDS + 2, f"the answer took {elapsed:.1f}s"


# ── What the bodies may carry ─────────────────────────────────────────────────


def test_a_failing_probe_carries_no_credential_no_connection_string_and_no_model(
    client: TestClient,
    app: FastAPI,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    """The 503 is where the leak would be: an exception's own text names the host.

    The failure raised here carries the DSN, its password, its host and its
    port, and the model is left unloaded so the other check fails too. Neither
    the full response nor a log line may contain any of it — a readiness probe
    is unauthenticated, so whatever it renders is public.
    """
    engine = InferenceEngine()
    app.state.face_engine = engine
    app.state.engine = RecordingEngine(
        connect_failure=OperationalError(
            "connect", None, Exception(f"could not connect to {_SECRET_DSN}")
        )
    )

    with caplog.at_level(logging.WARNING):
        response = client.get(_READY)

    assert response.status_code == 503
    for needle in _SECRETS:
        assert needle not in response.text, f"the body carries {needle!r}"
        assert needle not in caplog.text, f"a log line carries {needle!r}"
    # What the log does say, and the reason it exists: the failure's type, which
    # is the one fact separating "the database is down" from "the probe itself
    # is broken". The type name only — never the exception's text, which is
    # where the DSN above lives.
    assert "OperationalError" in caplog.text
    # The liveness body cannot leak either, and saying so is one assertion:
    # it is a constant, so the only question is whether it stayed one.
    assert client.get(_HEALTHZ).text == '{"status":"ok"}'


def test_neither_probe_can_be_cached(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """Both verdicts are about now, and neither says when it stops being true.

    A cache that stored a 200 would hand a load balancer a process that was
    ready when the response was minted — the same failure as remembering the
    verdict in this process, one hop further out.
    """
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    app.state.face_engine = engine
    app.state.engine = RecordingEngine()

    for response in (client.get(_HEALTHZ), client.get(_READY)):
        assert response.headers["cache-control"] == "no-store"


# ── The gate ──────────────────────────────────────────────────────────────────


def test_both_probes_are_unauthenticated_and_the_rest_of_the_app_is_not(
    client: TestClient, app: FastAPI, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The exemption is the two probes' to have, and no other path inherits it."""
    engine = InferenceEngine()
    _initialized(engine, monkeypatch)
    app.state.face_engine = engine
    app.state.engine = RecordingEngine()

    assert client.get(_HEALTHZ).status_code == 200
    assert client.get(_READY).status_code == 200

    # Carries no token, exactly as the two above: what makes them different is
    # the named set, not the request.
    for path in (_REGISTER, "/openapi.json"):
        refused = client.post(path) if path == _REGISTER else client.get(path)
        assert refused.status_code == 401
        assert refused.headers["www-authenticate"].startswith("Bearer")


def test_the_exempt_list_is_a_named_set_that_the_probes_are_members_of(
    client: TestClient,
) -> None:
    """R13: membership is a set in ``auth/middleware.py``, not a literal in a route.

    Asserted as containment rather than equality so a later task adding a path
    of its own (``/metrics``) extends the set instead of having to edit this.
    The scaffold's ``/health`` is gone from it: the path it named is no longer
    served by anything.
    """
    assert {_HEALTHZ, _READY} <= set(UNAUTHENTICATED_PATHS)
    assert "/health" not in UNAUTHENTICATED_PATHS


def test_the_exemption_is_exact_so_a_path_under_a_probe_still_meets_the_gate(
    client: TestClient,
) -> None:
    """A probe's exemption may not extend to whatever is routed below it."""
    assert client.get(f"{_HEALTHZ}/deep").status_code == 401
    assert client.get(f"{_READY}/").status_code == 401


# ── The document a client reads ───────────────────────────────────────────────


def test_the_openapi_document_declares_the_probes_and_their_failure_status(
    client: TestClient,
) -> None:
    paths = main.app.openapi()["paths"]

    assert _HEALTHZ in paths
    assert _READY in paths
    assert "503" in paths[_READY]["get"]["responses"]
    assert "200" in paths[_HEALTHZ]["get"]["responses"]
    # The scaffold's endpoint, superseded: the plan names /healthz, and a
    # second liveness route answering a different name is one nobody maintains.
    assert "/health" not in paths


# ── Startup: the states readiness cannot report ───────────────────────────────


def _load_config_again() -> None:
    """Execute a fresh copy of ``config.py``, as a starting process does.

    Under its own module name so the session's imported ``config`` is left
    exactly as it was — the failure under test is at import, and this is the
    one way to observe it without breaking every other test that has already
    imported the real module.
    """
    spec = importlib.util.spec_from_file_location(
        "config_under_a_broken_environment", config_module.__file__
    )
    assert spec is not None
    assert spec.loader is not None
    spec.loader.exec_module(importlib.util.module_from_spec(spec))


@pytest.mark.parametrize(
    ("setting", "value"),
    [
        pytest.param("MATCH_MAX_DISTANCE", None, id="missing"),
        pytest.param("MATCH_MAX_DISTANCE", "3", id="out-of-range"),
    ],
)
def test_a_configuration_the_service_cannot_run_with_stops_it_at_startup(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path, setting: str, value: str | None
) -> None:
    """R5: there is no "unready" state for a broken configuration, and no endpoint.

    ``config = Config()`` runs while ``config`` is imported, so a missing or
    out-of-range setting means the process never starts: no server to answer
    ``/ready``, no worker to poll a queue. What a test can pin is the refusal
    itself — and that it is a refusal, not a default quietly filled in.
    """
    monkeypatch.chdir(tmp_path)  # a developer's .env must not fill the setting in
    if value is None:
        monkeypatch.delenv(setting, raising=False)
    else:
        monkeypatch.setenv(setting, value)

    with pytest.raises(ValidationError):
        _load_config_again()


# ── The worker, whose readiness is not an HTTP answer ─────────────────────────


def test_the_workers_readiness_story_is_documented() -> None:
    """The worker cannot be probed, so what it does instead has to be written down.

    Nothing here runs the worker — it is a separate entrypoint with its own
    integration suite. What this pins is that the three claims a deployment
    depends on are stated where a reader will find them, so the next change to
    the entrypoint has a contract to break loudly rather than quietly.
    """
    document = Path(__file__).resolve().parents[3] / "docs" / "readiness.md"
    assert document.is_file(), "docs/readiness.md is where the worker's story lives"

    text = " ".join(document.read_text(encoding="utf-8").split())

    assert "runs no HTTP server" in text
    assert "logs its readiness once, at startup" in text
    assert "exits non-zero when the model cannot load" in text
    # And that the two probes are the API's, not something the worker answers.
    assert "/healthz" in text and "/ready" in text
