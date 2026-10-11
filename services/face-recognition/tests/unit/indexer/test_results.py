"""Unit tests for result assembly and publication in ``indexer/results``.

The publisher is a stub, so nothing here reaches a queue: each test hands the
stage a job and an outcome and reads back the body it would have sent. What is
under test is the message — the correlation fields it copies, the ``completed``
result it publishes when nothing was found, the failure code it was handed, the
time it stamps, and the things it may never carry.

That last one is asserted on the **serialised body**, not on the object, because
the body is what goes on the wire: searching the assembled model would prove
nothing about what a consumer receives. Several tests hand the stage inputs a
valid producer could not even send — a job whose location is a signed URL, a job
subclass carrying image bytes, a match subclass carrying a name and a vector —
to show the guarantee is structural: ``ResultMessage`` has no field for any of
it to land in, and the contract's own ``Match`` schema is what serialises even a
wider match.
"""

from __future__ import annotations

import inspect
import json
import time
from typing import Any
from uuid import UUID

import pytest
from pydantic import ValidationError

from indexer.pipeline import InvalidImageError
from indexer.results import publish_result
from schemas.messages import (
    SCHEMA_VERSION,
    JobMessage,
    Match,
    ResultMessage,
    parse_result_message,
)

pytestmark = pytest.mark.unit

# The job's three correlation values, taken from the contract's own fixture
# shape: a result copies them, and they are pairwise distinct, so a result that
# transposed any two of them fails rather than passing on a shared value.
_JOB_KEY = "evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f/photo:b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"
_EVENT_ID = "5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f"
_PHOTO_ID = "b7a1c2d3-e4f5-4a6b-8c9d-0e1f2a3b4c5d"

_USER = UUID("3d1c9f7a-4b2e-4c8d-9f1a-6e5b2c7d8a90")
_OTHER_USER = UUID("9f2b7e5c-1a3d-4b6f-8c9e-2d4a6b8c0e1f")

# A frozen publication time, so the bytes can be compared whole. The one test
# that asserts the default does so against a window around the call, never a
# frozen value.
_FROZEN_TIME = 1730000004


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


@pytest.fixture
def job() -> JobMessage:
    """A valid job whose three correlation values are all distinct."""
    return JobMessage(
        schema_version="1.0",
        job_key=_JOB_KEY,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        bucket="smartdrive-event-photos",
        object_key=f"events/{_EVENT_ID}/{_PHOTO_ID}.jpg",
        enqueued_at=1730000000,
    )


def _published(publisher: StubPublisher) -> dict[str, Any]:
    """The single body the publisher was handed, decoded — the bytes on the wire."""
    assert publisher.calls == 1, f"expected exactly one publish, saw {publisher.calls}"
    return json.loads(publisher.bodies[0])


def _assert_absent(body: str, *secrets: str) -> None:
    """None of ``secrets`` occurs in the published body's strings, decoded.

    The search reads the body through ``json.loads`` rather than scanning the
    serialised text, because JSON escaping defeats a literal search: a secret
    carrying a quote, a backslash or a control character is written in another
    spelling, so ``secret in body`` would be false while the value sits in the
    payload whole. Decoding compares the needle against what a consumer actually
    reads.
    """
    decoded = json.loads(body)
    for secret in secrets:
        assert secret, "an empty secret would pass vacuously"
        assert not _occurs(decoded, secret), f"the payload carried {secret!r}"


def _occurs(node: Any, needle: str) -> bool:
    """Whether ``needle`` occurs in any string of the decoded JSON ``node``."""
    if isinstance(node, str):
        return needle in node
    if isinstance(node, dict):
        return any(_occurs(key, needle) or _occurs(value, needle) for key, value in node.items())
    if isinstance(node, list):
        return any(_occurs(item, needle) for item in node)
    return False


# ── Every terminal outcome publishes ─────────────────────────────────────────


async def test_a_photo_with_no_faces_publishes_a_completed_result(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """Zero faces is an answer, and it is published — not skipped.

    A result that is never sent reads to Events like a job still in flight,
    which is the one thing the contract's "publish for every terminal outcome"
    rule exists to prevent. The empty list is the answer: processed, nothing
    found.
    """
    returned = await publish_result(job, faces_detected=0, matches=[], publisher=publisher)

    assert returned is None, "success is the absence of an exception, not a status to test"
    payload = _published(publisher)
    assert payload["status"] == "completed"
    assert payload["faces_detected"] == 0
    assert payload["matches"] == []
    assert payload["error"] is None


async def test_a_photo_whose_faces_match_nobody_publishes_completed_the_same_way(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """Faces were found and none matched: still ``completed``, still an empty list.

    The count is the evidence that detection ran — so this outcome is
    distinguishable from the no-face photo, and both are distinguishable from
    "still pending" by the message existing at all.
    """
    await publish_result(job, faces_detected=2, matches=[], publisher=publisher)

    payload = _published(publisher)
    assert payload["status"] == "completed"
    assert payload["faces_detected"] == 2
    assert payload["matches"] == []
    assert payload["error"] is None


async def test_a_completed_job_is_published_as_the_exact_contract(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The whole body, field by field, against the contract's own field names.

    The frozen ``processed_at`` is injected so this comparison can be the whole
    message rather than the message minus the one field a clock fills.
    """
    match = Match(user_id=_USER, distance=0.19)

    await publish_result(
        job, faces_detected=1, matches=[match], processed_at=_FROZEN_TIME, publisher=publisher
    )

    assert _published(publisher) == {
        "schema_version": SCHEMA_VERSION,
        "job_key": _JOB_KEY,
        "event_id": _EVENT_ID,
        "photo_id": _PHOTO_ID,
        "status": "completed",
        "faces_detected": 1,
        "matches": [{"user_id": str(_USER), "distance": 0.19}],
        "error": None,
        "processed_at": _FROZEN_TIME,
    }


@pytest.mark.parametrize(
    ("code", "faces_detected"),
    [
        pytest.param("invalid_image", 0, id="nothing-detected"),
        pytest.param("incompatible_vector_version", 3, id="failed-after-detection"),
    ],
)
async def test_a_failure_publishes_the_code_the_caller_handed_it(
    code: str, faces_detected: int, job: JobMessage, publisher: StubPublisher
) -> None:
    """``failed`` carries the caller's code verbatim, and the count the caller knew.

    The code is an argument, not a lookup: this stage classifies nothing, so
    whatever stable name the caller derived is what Events receives. A job that
    failed after detection still reports how many faces were found; one that
    failed before it reports zero, which is the contract's word for "nobody
    found", not a guess.
    """
    await publish_result(
        job,
        faces_detected=faces_detected,
        matches=[],
        error=code,
        processed_at=_FROZEN_TIME,
        publisher=publisher,
    )

    payload = _published(publisher)
    assert payload["status"] == "failed"
    assert payload["error"] == code
    assert payload["faces_detected"] == faces_detected
    assert payload["matches"] == []


async def test_an_empty_code_is_still_a_failure(job: JobMessage, publisher: StubPublisher) -> None:
    """``error`` is compared against ``None``, not against truth.

    An empty string is a code the caller handed over — a broken or trimmed one,
    but the classification said "failed", and a status derived from ``if error``
    would publish ``completed`` beside it. The contract pairs the two fields,
    with ``error`` null exactly when the status is ``completed``, so the sentinel
    is what the status hangs on.
    """
    await publish_result(job, error="", publisher=publisher)

    payload = _published(publisher)
    assert payload["status"] == "failed"
    assert payload["error"] == ""


async def test_a_result_without_a_count_reports_zero(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """A caller that counted nothing omits the count, and zero is what is published.

    This is the shape a failure before detection takes — the code alone — and
    the default is the contract's own word for "nobody found", not a number this
    stage derives from the job: any other default would report a face count
    nobody observed.
    """
    await publish_result(job, error="invalid_image", publisher=publisher)

    payload = _published(publisher)
    assert payload["faces_detected"] == 0
    assert payload["status"] == "failed"


async def test_an_exception_is_not_a_code_and_cannot_be_published_as_one(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The failing code is an argument, not a lookup (R56).

    ``InferenceError`` and ``IncompatibleVectorError`` — the two failures on
    this path that carry no ``code`` of their own — are classified by the
    consumer, not here. Feeding a typed pipeline failure to this stage must not
    yield a published code: the contract's ``error`` is a string, so a raise
    from assembly and an empty queue is the correct outcome. A module that had
    grown a ``getattr(exc, "code")`` shortcut would publish ``invalid_image``
    here instead.
    """
    # Outside the declared type on purpose, which is the caller a runtime
    # annotation cannot stop: ``Any`` lets the call through so that the refusal,
    # not the annotation, is what the test observes.
    failure: Any = InvalidImageError("the bytes are not an image")

    with pytest.raises(ValidationError):
        await publish_result(job, error=failure, publisher=publisher)

    assert publisher.calls == 0


# ── Correlation ──────────────────────────────────────────────────────────────


async def test_the_result_correlates_with_the_job_it_answers(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The three identifiers are the job's own, each in its own field.

    They are pairwise distinct in the fixture, so a transposed pair fails here
    rather than passing on a value that happens to fit both fields.
    """
    assert len({job.job_key, job.event_id, job.photo_id}) == 3

    await publish_result(job, faces_detected=1, matches=[], publisher=publisher)

    result = parse_result_message(publisher.bodies[0])
    assert result.job_key == job.job_key
    assert result.event_id == job.event_id
    assert result.photo_id == job.photo_id
    assert (result.event_id, result.photo_id) != (job.photo_id, job.event_id)


# ── The round trip ───────────────────────────────────────────────────────────


async def test_the_published_body_parses_back_through_the_contract(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """What this stage publishes is what the contract's own parser accepts.

    ``parse_result_message`` is the consumer's reader, so parsing the published
    body with it is the round trip: there is no second serialiser to drift from
    the contract, and the matches survive it with their values intact.
    """
    matches = [Match(user_id=_USER, distance=0.19), Match(user_id=_OTHER_USER, distance=0.42)]

    await publish_result(job, faces_detected=2, matches=matches, publisher=publisher)

    (body,) = publisher.bodies
    assert isinstance(body, str), "the publisher is handed the serialised body, not the model"
    result = parse_result_message(body)
    assert result == ResultMessage(
        schema_version=SCHEMA_VERSION,
        job_key=job.job_key,
        event_id=job.event_id,
        photo_id=job.photo_id,
        status="completed",
        faces_detected=2,
        matches=matches,
        error=None,
        processed_at=result.processed_at,
    )


async def test_the_matches_are_published_in_the_order_they_were_handed(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The order is ``match_faces``'s, and this stage does not re-apply it.

    Task 12 already orders the collapsed list by ascending distance with the
    user id as the tiebreak — the documentation's "result assembler's rule",
    delivered one stage earlier. Sorting again here would be a second guard that
    never fires against that stage, and it would hide the day that stage's rule
    changed; so the list is passed through as given. Handing it an unsorted list
    is what makes the pass-through visible.
    """
    handed = [Match(user_id=_OTHER_USER, distance=0.42), Match(user_id=_USER, distance=0.19)]

    await publish_result(job, faces_detected=1, matches=handed, publisher=publisher)

    published = _published(publisher)["matches"]
    assert [entry["user_id"] for entry in published] == [str(_OTHER_USER), str(_USER)]


async def test_a_distance_is_published_with_its_full_precision(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The distance goes on the wire as it arrived — not rounded, not reformatted.

    A distance is a ranking, so rounding it moves matches past each other by an
    amount the caller never decided; the value is the index's own comparison and
    this stage is not a place that alters it. The value below has more precision
    than any rounding would keep, which is what makes the pass-through visible.
    """
    distance = 0.12345678901234568

    await publish_result(
        job,
        faces_detected=1,
        matches=[Match(user_id=_USER, distance=distance)],
        publisher=publisher,
    )

    assert _published(publisher)["matches"][0]["distance"] == distance


# ── What may never go on the wire ────────────────────────────────────────────


def test_the_leak_search_is_not_defeated_by_json_escaping() -> None:
    """A needle the wire escapes is still found, because the search reads the payload.

    A literal search of the serialised text is defeated by JSON escaping: a
    secret carrying a quote, a backslash or a control character is written in
    another spelling, so ``secret in body`` is false while ``json.loads(body)``
    holds the value whole — the assertion would pass on a genuine leak. The body
    here is the spelling escaping produces; the search must still see the needle
    a consumer would read.
    """
    needle = 'p"a\\s\ns'
    body = json.dumps({"job_key": needle})

    with pytest.raises(AssertionError):
        _assert_absent(body, needle)


class _JobWithMoreThanTheContract(JobMessage):
    """A job carrying fields the contract declares nowhere — what a caller might hand over."""

    image_base64: str = ""
    signed_url: str = ""


class _MatchWithMoreThanTheContract(Match):
    """A match that knows more about a user than the contract publishes."""

    name: str = ""
    image_url: str = ""
    embedding: str = ""


async def test_a_signed_url_in_the_jobs_location_never_reaches_the_wire(
    publisher: StubPublisher,
) -> None:
    """The location is never copied — not even a URL that no validator would admit.

    ``JobMessage`` refuses ``://`` in ``bucket`` and ``object_key``, so this job
    is built with ``model_construct``, which skips validation: it is the shape a
    producer would have to send to get a signed URL onto this path at all. The
    result copies three named identifiers and never the location, so the
    credential and the signature stay in the job — and the serialised body is
    where that is checked, because that is what a consumer would receive.
    """
    job = JobMessage.model_construct(
        schema_version="1.0",
        job_key=_JOB_KEY,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        bucket="https://b2.example.com/?X-Amz-Credential=AKIAEXAMPLE%2FSECRETKEY",
        object_key=(
            "https://b2.example.com/events/p.jpg"
            "?X-Amz-Signature=deadbeefcafebabefeedface&X-Amz-Credential=AKIAEXAMPLE"
        ),
        enqueued_at=1730000000,
    )

    await publish_result(
        job, faces_detected=1, matches=[Match(user_id=_USER, distance=0.19)], publisher=publisher
    )

    body = publisher.bodies[0]
    _assert_absent(
        body,
        job.bucket,
        job.object_key,
        "X-Amz-Signature",
        "X-Amz-Credential",
        "AKIAEXAMPLE",
        "SECRETKEY",
        "://",
    )


async def test_extra_context_on_the_job_never_reaches_the_wire(publisher: StubPublisher) -> None:
    """A job subclass carrying image bytes and a signed URL publishes neither.

    The extra fields are declared on a subclass, not smuggled in, so they are
    real attributes of the object handed in — and they still cannot be
    published, because the result is assembled from three named fields of the
    job and has no field for anything else. The key set is asserted too: the
    payload's shape, not a filter over it, is what keeps them out.
    """
    job = _JobWithMoreThanTheContract(
        schema_version="1.0",
        job_key=_JOB_KEY,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        bucket="smartdrive-event-photos",
        object_key=f"events/{_EVENT_ID}/{_PHOTO_ID}.jpg",
        enqueued_at=1730000000,
        image_base64="iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==",
        signed_url="https://b2.example.com/p.jpg?X-Amz-Signature=feedfacecafe",
    )

    await publish_result(job, faces_detected=0, matches=[], publisher=publisher)

    body = publisher.bodies[0]
    _assert_absent(
        body, job.image_base64, job.signed_url, "X-Amz-Signature", "image_base64", "signed_url"
    )
    assert set(json.loads(body)) == set(ResultMessage.model_fields)


async def test_a_match_publishes_only_the_users_id_and_a_distance(publisher: StubPublisher) -> None:
    """A match wider than the contract is serialised by the contract's own schema.

    The match here is an instance of a ``Match`` subclass carrying a name, an
    image URL and a vector string; pydantic validates it as a ``Match`` and
    serialises it with ``Match``'s schema, so the two contract fields are the
    only ones written. A name, an image and a vector is exactly the "user data"
    a result must never carry — an id is what correlates a match with Events'
    own records.
    """
    job = JobMessage(
        schema_version="1.0",
        job_key=_JOB_KEY,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        bucket="smartdrive-event-photos",
        object_key=f"events/{_EVENT_ID}/{_PHOTO_ID}.jpg",
        enqueued_at=1730000000,
    )
    match = _MatchWithMoreThanTheContract(
        user_id=_USER,
        distance=0.19,
        name="Ada Lovelace",
        image_url="https://b2.example.com/ada.jpg?X-Amz-Signature=deadbeef",
        embedding="0.1,0.2,0.3",
    )

    await publish_result(job, faces_detected=1, matches=[match], publisher=publisher)

    body = publisher.bodies[0]
    _assert_absent(body, match.name, match.image_url, match.embedding, "X-Amz-Signature")
    published = json.loads(body)
    assert published["matches"] == [{"user_id": str(_USER), "distance": 0.19}]
    assert set(published["matches"][0]) == set(Match.model_fields)


async def test_the_payload_is_exactly_the_contract_and_nothing_else(
    publisher: StubPublisher,
) -> None:
    """Every key at every level is the contract's, on a clean job with a match.

    The two halves together are the structural claim: the payload's shape is
    the contract's shape, so a field added upstream cannot silently become a
    field published downstream.
    """
    job = JobMessage(
        schema_version="1.0",
        job_key=_JOB_KEY,
        event_id=_EVENT_ID,
        photo_id=_PHOTO_ID,
        bucket="smartdrive-event-photos",
        object_key=f"events/{_EVENT_ID}/{_PHOTO_ID}.jpg",
        enqueued_at=1730000000,
    )

    await publish_result(
        job, faces_detected=1, matches=[Match(user_id=_USER, distance=0.19)], publisher=publisher
    )

    published = json.loads(publisher.bodies[0])
    assert set(published) == set(ResultMessage.model_fields)
    assert set(published["matches"][0]) == set(Match.model_fields)


async def test_a_match_the_contract_does_not_recognise_is_refused_not_published(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """Unknown fields are forbidden, so a wider dict cannot ride through this stage.

    The refusal happens at assembly, before anything is sent: a caller handing a
    dict that carries a name must be told, not quietly stripped and published as
    if it were the contract — and certainly not sent with the name in it.
    """
    # A plain dict a caller might hand over, annotated out of the way: the
    # declared type is ``Sequence[Match]``, and the point of the test is that
    # the runtime contract refuses this before anything is sent.
    wider: Any = [{"user_id": str(_USER), "distance": 0.19, "name": "Ada Lovelace"}]

    with pytest.raises(ValidationError):
        await publish_result(job, faces_detected=1, matches=wider, publisher=publisher)

    assert publisher.calls == 0


async def test_the_services_own_credentials_are_not_in_the_payload(
    job: JobMessage, publisher: StubPublisher, monkeypatch: pytest.MonkeyPatch
) -> None:
    """The configured object-storage credentials stay where they belong.

    The credentials the process carries are sentinels set here rather than
    values read back from the environment: a test that searched ``os.environ``
    would, on failure, print whatever the developer had exported — today the
    conftest pins test values, but that is one edit away from a live key in a
    test log. The sentinels really are in the environment for the duration of
    the call, so this still asserts on the wire bytes that a result which had
    grown a debug field, a client or a location would show one of them.
    """
    monkeypatch.setenv("B2_ACCESS_KEY_ID", "sentinel-access-key-id")
    monkeypatch.setenv("B2_SECRET_ACCESS_KEY", "sentinel-secret-access-key")

    await publish_result(job, faces_detected=0, matches=[], publisher=publisher)

    _assert_absent(
        publisher.bodies[0],
        "sentinel-access-key-id",
        "sentinel-secret-access-key",
    )


# ── The timestamp ────────────────────────────────────────────────────────────


async def test_processed_at_is_unix_seconds_at_the_moment_of_publication(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The default stamp is now, as an integer, and the test never freezes the clock.

    The window is taken around the call itself, so this pins "the moment of
    publication" without asserting a value the wall clock would have to
    reproduce; the integer check is the "unix seconds" half — a float would
    carry sub-second precision the contract does not describe.
    """
    before = int(time.time())

    await publish_result(job, faces_detected=0, matches=[], publisher=publisher)

    after = int(time.time())
    stamp = _published(publisher)["processed_at"]
    assert isinstance(stamp, int)
    assert before <= stamp <= after


async def test_the_publication_time_can_be_pinned_by_the_caller(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """A caller that recorded the moment itself publishes its own timestamp."""
    await publish_result(
        job, faces_detected=0, matches=[], processed_at=_FROZEN_TIME, publisher=publisher
    )

    assert _published(publisher)["processed_at"] == _FROZEN_TIME


# ── A publish failure is the caller's to see ─────────────────────────────────


async def test_a_publish_failure_reaches_the_caller_unchanged(
    job: JobMessage, publisher: StubPublisher
) -> None:
    """The exception from the publisher is raised as itself, once, and nothing else follows.

    The caller acknowledges the input message only after this returns, so a
    failure to publish must not be swallowed, retried or converted into a return
    value: a job whose result never reached the queue has to look exactly like
    what it is — an unacknowledged message that SQS will redeliver, which is the
    crash window ``processed_jobs`` exists to cover. Exactly one send was
    attempted, so no failure produced a second one.
    """
    publisher.failure = PublishRefusedError("the results queue refused the send")

    with pytest.raises(PublishRefusedError) as caught:
        await publish_result(job, faces_detected=1, matches=[], publisher=publisher)

    assert caught.value is publisher.failure
    assert publisher.calls == 1
    assert len(publisher.bodies) == 1


# ── The seam ─────────────────────────────────────────────────────────────────


def test_the_publisher_is_injected_and_required() -> None:
    """The seam is a parameter, not a module global, a factory or a registry (R57).

    Nothing here imports a queue client or reads a queue URL: the caller hands
    in the one awaitable that puts the body somewhere, which is what lets Task
    14 wire the real SQS publisher and these tests wire a stub. There is no
    ``**kwargs`` for a caller to hand extra context through, either.
    """
    parameters = inspect.signature(publish_result).parameters

    assert parameters["publisher"].kind is inspect.Parameter.KEYWORD_ONLY
    assert parameters["publisher"].default is inspect.Parameter.empty
    assert not any(p.kind is inspect.Parameter.VAR_KEYWORD for p in parameters.values())
