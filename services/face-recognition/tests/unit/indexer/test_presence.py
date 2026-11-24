"""Unit tests for presence publication in ``indexer/presence``.

The publisher is a stub, so nothing here reaches a queue: a test hands the stage
one photograph the scan found the new user in and reads back the body it would
have sent. A presence is not a result — it answers no job — so what is under
test is the body's own shape: the two identifiers the stored face was indexed
under, the user the scan found in it, the distance that found them, and the
moment it was published.

What is asserted is the **serialised body**, not the assembled model, because
the body is what goes on the results queue. The round trip through the
contract's own parser is the consumer's read of it, and it is done through the
queue's dispatcher rather than a single-type reader, so the body also has to
declare itself as the presence it is.
"""

from __future__ import annotations

import inspect
import json
import time
from typing import Any
from uuid import UUID

import pytest

from indexer.presence import publish_presence
from schemas.messages import (
    SCHEMA_VERSION,
    PresenceMessage,
    parse_results_queue_message,
)

pytestmark = pytest.mark.unit

# The stored face's two identifiers, taken from the contract's own fixture
# shape, and pairwise distinct — so a presence that transposed them fails here
# rather than passing on a value that happens to fit both fields.
_EVENT_ID = "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
_PHOTO_ID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"

_USER = UUID("3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90")

# The scan's own comparison for that stored face: lower is better, and this is
# not a confidence. The value has more precision than any rounding would keep,
# which is what makes the pass-through visible.
_DISTANCE = 0.12345678901234568


# ── Doubles ──────────────────────────────────────────────────────────────────


class StubPublisher:
    """The publisher seam: it records what it was handed, or fails like a queue.

    Bodies are recorded before the failure is raised, so a test can tell "the
    send was attempted and refused" from "nothing was ever assembled" — and
    ``calls`` is counted apart from ``bodies`` so a retry would show up as a
    second call rather than a second body.
    """

    def __init__(self) -> None:
        self.calls = 0
        self.bodies: list[str] = []
        self.failure: BaseException | None = None

    async def __call__(self, body: str) -> None:
        self.calls += 1
        self.bodies.append(body)
        if self.failure is not None:
            raise self.failure


class PublishRefusedError(Exception):
    """A stand-in for whatever the real publisher raises — SQS refusing the send."""


@pytest.fixture
def publisher() -> StubPublisher:
    return StubPublisher()


def _published(publisher: StubPublisher) -> dict[str, Any]:
    """The single body the publisher was handed, decoded — the bytes on the wire."""
    assert publisher.calls == 1, f"expected exactly one publish, saw {publisher.calls}"
    return json.loads(publisher.bodies[0])


# ── The round trip ───────────────────────────────────────────────────────────


async def test_the_published_body_parses_back_through_the_contract(
    publisher: StubPublisher,
) -> None:
    """What this stage publishes is what the results queue's reader accepts.

    ``parse_results_queue_message`` is the consumer's entrance, and it chooses
    the model by the ``message_type`` the body declares — so parsing with it
    shows both that the body is a presence the dispatcher recognises and that it
    carries the values it was handed, with nothing dropped or renamed on the
    way. The two ids are pairwise distinct in the fixture, so each equality is
    also the check that neither was published in the other's field.
    """
    returned = await publish_presence(
        publisher=publisher,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        user_id=_USER,
        distance=_DISTANCE,
    )

    assert returned is None, "success is the absence of an exception, not a status to test"
    (body,) = publisher.bodies
    assert isinstance(body, str), "the publisher is handed the serialised body, not the model"
    presence = parse_results_queue_message(body)
    assert isinstance(presence, PresenceMessage)
    assert presence.event_id == _EVENT_ID
    assert presence.photo_id == _PHOTO_ID
    assert presence.user_id == _USER
    assert presence.distance == _DISTANCE


async def test_the_presence_is_published_as_the_exact_contract(publisher: StubPublisher) -> None:
    """The whole body, field by field, against the contract's own field names.

    ``matched_at`` is the one field a clock fills, so it is excluded from the
    comparison rather than pinned — its value and its type are the subject of
    their own test below. The key set is asserted as well as the values, because
    a presence's shape is the contract: it is its own type rather than a result,
    so the body has neither a ``job_key`` nor a status to carry, and a field
    added here would be a field the consumer has to learn.
    """
    await publish_presence(
        publisher=publisher,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        user_id=_USER,
        distance=_DISTANCE,
    )

    published = _published(publisher)
    assert set(published) == set(PresenceMessage.model_fields)
    assert published | {"matched_at": None} == {
        "message_type": "presence",
        "schema_version": SCHEMA_VERSION,
        "event_id": _EVENT_ID,
        "photo_id": _PHOTO_ID,
        "user_id": str(_USER),
        "distance": _DISTANCE,
        "matched_at": None,
    }


# ── The timestamp ────────────────────────────────────────────────────────────


async def test_matched_at_is_unix_seconds_at_the_moment_of_publication(
    publisher: StubPublisher,
) -> None:
    """The stamp is now, as an integer, and the test never freezes the clock.

    The window is taken around the call itself, so this pins "the moment of
    publication" without asserting a value the wall clock would have to
    reproduce; the integer check is the "unix seconds" half — a float would
    carry sub-second precision the contract does not describe. Nothing injects
    it: like a result's ``processed_at``, a caller that could set it would only
    be a test wanting to, and the field's own value would then say nothing about
    when the message was published.
    """
    before = int(time.time())

    await publish_presence(
        publisher=publisher,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        user_id=_USER,
        distance=_DISTANCE,
    )

    after = int(time.time())
    stamp = _published(publisher)["matched_at"]
    assert isinstance(stamp, int)
    assert before <= stamp <= after


# ── A publish failure is the caller's to see ─────────────────────────────────


async def test_a_publish_failure_reaches_the_caller_unchanged(
    publisher: StubPublisher,
) -> None:
    """The exception from the publisher is raised as itself, once, and nothing else follows.

    The caller records the scan as done only after every presence this stage
    published returned, so a failure to publish must not be swallowed, retried
    or converted into a return value: a match whose message never reached the
    queue has to look exactly like what it is — an unacknowledged message that
    SQS will redeliver, which is the crash window the scan's ledger exists to
    cover. Exactly one send was attempted, so no failure produced a second one.
    """
    publisher.failure = PublishRefusedError("the results queue refused the send")

    with pytest.raises(PublishRefusedError) as caught:
        await publish_presence(
            publisher=publisher,
            event_id=_EVENT_ID,
            photo_id=_PHOTO_ID,
            user_id=_USER,
            distance=_DISTANCE,
        )

    assert caught.value is publisher.failure
    assert publisher.calls == 1
    assert len(publisher.bodies) == 1


# ── The seam ─────────────────────────────────────────────────────────────────


def test_every_argument_is_keyword_only() -> None:
    """The whole signature is keyword-only, ``publisher`` included.

    The three identifiers and the distance are all values a caller holds at the
    call site, and a positional call would let a transposed pair of ids publish
    a match against the wrong photograph silently. There is no ``**kwargs`` for
    a caller to hand extra context through, either — the body is the contract's
    own.
    """
    parameters = inspect.signature(publish_presence).parameters

    assert set(parameters) == {"publisher", "event_id", "photo_id", "user_id", "distance"}
    for parameter in parameters.values():
        assert parameter.kind is inspect.Parameter.KEYWORD_ONLY, parameter.name
        assert parameter.default is inspect.Parameter.empty, parameter.name
