"""The worker entrypoint: what it builds, and what it hands to what it builds.

The worker is the second process from the service's one image, and it builds the
same singletons the API's lifespan builds — a face engine, a database, a storage
adapter, a queue consumer — from the same settings, in the order that matters.
Nothing here starts the loop or reaches a service: every collaborator is
replaced, and what is asserted is the *argument list* each one was handed,
because that is where this process's decisions are. The settings it runs with
are deliberately not the ones that ship: ``hog``/``1`` are the defaults and also
the literals a hard-coded engine would carry, so a test that ran with them would
pass whether the process read the configuration or not — the same reason the
lifespan's byte cap is tested at 3 MiB.
"""

from __future__ import annotations

from typing import Any
from unittest.mock import AsyncMock, MagicMock

import pytest

import sqs_client
import worker

pytestmark = pytest.mark.unit

_BYTES_PER_MB = 1024 * 1024


class _Engine:
    """The face engine, recorded rather than loaded: ``initialize`` imports dlib."""

    def __init__(self) -> None:
        self.arguments: dict[str, Any] = {}
        self.initialized = False

    def initialize(self) -> None:
        self.initialized = True


@pytest.fixture
def collaborators(monkeypatch: pytest.MonkeyPatch) -> dict[str, Any]:
    """Everything ``_serve_jobs`` builds, replaced, with the arguments recorded.

    The two mocks that have to be awaitable are the queue client's context
    manager and the consumer's ``run``: ``_serve_jobs`` enters the first and
    awaits the second, and both would otherwise reach a real network or spin for
    ever. Signal handlers are replaced too — installing them on a running loop
    from inside a test is a change to the test process, not to the worker.
    """
    recorded: dict[str, Any] = {}
    engine = _Engine()

    def engine_factory(**kwargs: Any) -> _Engine:
        recorded["engine_arguments"] = kwargs
        return engine

    def storage_factory(**kwargs: Any) -> MagicMock:
        recorded["storage_arguments"] = kwargs
        recorded["storage"] = storage = MagicMock()
        # Awaitable, because the loop's end closes it: the adapter owns a client
        # for the process's life, and the worker is the thing that releases it.
        storage.aclose = AsyncMock()
        return storage

    def consumer_factory(**kwargs: Any) -> MagicMock:
        recorded["consumer_arguments"] = kwargs
        return MagicMock(stop=MagicMock(), run=AsyncMock())

    client = MagicMock()
    client.__aenter__ = AsyncMock(return_value=client)
    client.__aexit__ = AsyncMock(return_value=False)
    session = MagicMock()
    session.create_client.return_value = client
    database = MagicMock()
    database.dispose = AsyncMock()

    monkeypatch.setattr(worker, "InferenceEngine", engine_factory)
    monkeypatch.setattr(worker, "S3Storage", storage_factory)
    monkeypatch.setattr(worker, "JobConsumer", consumer_factory)
    monkeypatch.setattr(worker, "create_engine", lambda dsn: database)
    monkeypatch.setattr(worker, "create_session_factory", lambda engine_: MagicMock())
    monkeypatch.setattr(worker, "_install_signal_handlers", lambda consumer: None)
    monkeypatch.setattr(sqs_client.aiobotocore.session, "get_session", lambda: session)

    recorded["engine"] = engine
    return recorded


async def test_the_worker_hands_the_engine_the_configured_knobs(
    collaborators: dict[str, Any], monkeypatch: pytest.MonkeyPatch
) -> None:
    """The detector and the jitter count are the deployment's, not the engine's defaults.

    These two settings move the encoding and are recorded in the preprocessing
    identity, so a worker that ran with hard-coded values would sign the vectors
    it wrote with an identity the deployment never configured: the recorded
    version would say ``det=cnn+jit=3`` while the pixels had gone through ``hog``
    at one jitter, and the index would hold two populations the identity cannot
    tell apart. ``cnn``/``3`` are the values here because nothing would guess
    them — with ``hog``/``1`` this test would pass against a hard-coded engine.
    """
    tuned = worker.config.model_copy(update={"face_detection_model": "cnn", "num_jitters": 3})
    monkeypatch.setattr(worker, "config", tuned)

    assert await worker._serve_jobs() == 0

    assert collaborators["engine_arguments"] == {"detection_model": "cnn", "num_jitters": 3}
    assert collaborators["engine"].initialized is True


async def test_the_worker_bounds_storage_by_the_configured_image_size(
    collaborators: dict[str, Any], monkeypatch: pytest.MonkeyPatch
) -> None:
    """The fetch cap is the deployment's setting, and it is the API's number too.

    Two processes read image bytes and each has a seam for the cap: the API stops
    reading an upload one byte past the limit, the worker refuses an object whose
    declared size is past its own. They have to be the same number — a photo one
    accepts must be one the other fetches — and the adapter no longer carries a
    literal of its own, so the setting is all there is. 3 MiB is not the shipped
    value for the reason the lifespan's copy of this states: the literal that was
    there and the setting's default are the same number, and a test that compared
    the two as they are would pass either way.
    """
    tuned = worker.config.model_copy(update={"max_image_size_mb": 3})
    monkeypatch.setattr(worker, "config", tuned)

    assert await worker._serve_jobs() == 0

    assert collaborators["storage_arguments"] == {"max_size_bytes": 3 * _BYTES_PER_MB}
    # The consumer fetches through the adapter the settings produced, rather than
    # through one built beside it.
    assert collaborators["consumer_arguments"]["storage"] is collaborators["storage"]
    # And the loop's end releases the client that adapter holds. Nothing else in
    # the process does, so a worker that dropped this call would leave the pool
    # to the interpreter.
    collaborators["storage"].aclose.assert_awaited_once_with()


async def test_the_worker_returns_one_when_the_model_will_not_load(
    collaborators: dict[str, Any], monkeypatch: pytest.MonkeyPatch
) -> None:
    """A model that will not load stops the process before it polls anything.

    This is the order the module exists for: an engine that cannot run means the
    process must not take a message off the queue, because either answer it could
    give about that message is wrong — acknowledging a photo it never looked at,
    or failing one it never tried. The exit code is how a supervisor learns it,
    and the queue client is never built.
    """
    from indexer.inference import InferenceError

    monkeypatch.setattr(
        collaborators["engine"], "initialize", MagicMock(side_effect=InferenceError("no model"))
    )

    assert await worker._serve_jobs() == 1
    assert "consumer_arguments" not in collaborators
