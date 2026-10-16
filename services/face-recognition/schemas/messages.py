"""Versioned queue-message contracts — the wire layer of the asynchronous pipeline.

What travels over SQS, and only that: the job Events enqueues for this service and
the result this service publishes back, plus the pair the retroactive matching
feature adds — the scan request this service's API enqueues for its own worker
when a user registers, and the presence the worker publishes for each photograph
a scan finds that user in — one message per photograph, at the closest of the
user's stored faces in it. The HTTP layer's bodies live in ``api/schemas``;
nothing here imports a route, a database model or a storage client, and no route
imports this.

**Two queues, four types, and each body says which it is.** ``message_type`` is
read before a model is chosen — the mirror of the ``schema_version`` read and for
the same reason — so a malformed body is reported as the type it *declared* rather
than as whichever model happened to validate first. The job queue carries ``job``
and ``scan_request``; the results queue carries ``result`` and ``presence``. A
body declaring a type that rides the other queue is refused by name, and the four
names are a closed vocabulary, which is what makes any other value a payload in
the field's place: named, never quoted.

Two rules shape the job message. It carries an **object location**, never the
photo: no bytes, no crop, no embedding, no credential, no signed URL. And the
location is two plain fields, ``bucket`` and ``object_key``, so the configured
``s3_allowed_buckets`` allow-list applies to the message alone instead of to a
location that would have to be parsed first.

The result is published for every terminal outcome — a photo with no faces and a
photo whose faces match nobody both produce a ``completed`` message with an
empty ``matches`` list — so Events can tell "processed, nothing found" apart
from "still pending". Its score is a ``distance``: lower is better, and nothing
here relabels one as a ``confidence``, which would rank the other way round. A
presence carries a distance for the same reason and is a type of its own rather
than a result, because it answers no job: a result's ``job_key`` must be exactly
``evt:<event_id>/photo:<photo_id>`` on the consuming side, and a presence, which
names a match that already existed when the user registered, has no job to key.

Every field of every message is required: ``matches`` may be empty and ``error``
may be null, but neither may be absent, so a consumer reads a field without
first asking whether the producer sent it.

Both directions are parsed through :func:`parse_job_queue_message` and
:func:`parse_results_queue_message`, which raise :class:`ContractError` — and
every contract failure is **permanent**. An unparseable body, a missing field, an
unknown version and a location carrying a URL will none of them succeed on a
retry, so a consumer classifies by the type it caught and deletes the message.
The transient half of that taxonomy belongs to the storage and inference layers,
and combining the two is the consumer's job. The single-type parsers those
dispatchers were added beside stay for a caller that already knows which message
it holds, the worker reading the job queue being one.

The Events service exists now — it publishes a job for every uploaded photo and
consumes the results queue — so this contract is pinned from both ends: by the
fixtures in ``schemas/fixtures``, which the peer vendors and asserts against its
own decoder, and on this side by the round trip in
``tests/integration/test_contracts_e2e.py``, which puts the documented bodies on a
real queue and reads them back.
"""

from __future__ import annotations

import json
import re
from typing import TYPE_CHECKING, ClassVar, Final, Literal, TypeVar

# Runtime import on purpose: pydantic resolves a model's annotations when it
# validates, so `UUID` in a type-checking block would leave `user_id` an
# unresolved forward reference and the first parse would raise PydanticUserError.
from uuid import UUID  # noqa: TC003

from pydantic import BaseModel, ConfigDict, Field, ValidationError, field_validator

if TYPE_CHECKING:
    from collections.abc import Mapping
    from typing import Any

# The version both messages declare. Each model spells it as a `Literal`, which
# is what a checker reads, and every fixture is asserted against this name — so
# bumping one without the other fails the suite rather than shipping.
SCHEMA_VERSION: Final = "1.0"

# The one thing a bare bucket name or object key cannot carry. A signed URL is a
# legitimate-looking value inside a legitimate field — the unknown-field check
# passes it straight through — so it is checked for on its own.
_URL_SCHEME = "://"

# What a version looks like: `1.0`, `v3.1`, `1.2.0-rc1`, `1.0.0+build7`. Anchored
# and narrow on purpose — the echo exists so an operator can read the version a
# producer sent, so a value that is not one is a payload in the field's place and
# is named rather than quoted. A length cap alone would not do: a credential in a
# URL's userinfo sits inside the first few characters.
_VERSION = re.compile(r"v?\d+(\.\d+){0,3}(?:[-+][0-9A-Za-z.]{1,16})?")

# How much of a caller's text a failure may repeat. A field name is short by
# nature and a version is bounded above; every position a sender can fill is
# capped, so that none of them can carry a body out to a log.
_MAX_VERSION_ECHO = 64
_MAX_FIELD_NAME = 32
_MAX_DESCRIBED_FIELDS = 3
_MAX_DESCRIPTION = 256

_Model = TypeVar("_Model", bound=BaseModel)


class ContractError(Exception):
    """Base of every failure these contracts report.

    ``code`` is the stable, machine-readable name a consumer records — it is
    what a terminal ``failed`` result carries in its ``error`` field — and the
    message is for a human and is never parsed. Neither carries the body: an
    offending body can be base64 image bytes or a signed URL.

    Caller text reaches a failure only as a field name, and only up to
    :data:`_MAX_FIELD_NAME` characters of it — a key is as long as its sender
    likes, and a payload-sized one is not a name. ``schema_version`` is the one
    value that may be echoed, and only when it is a version; see
    :func:`_version_text`.

    ``permanent`` is a class attribute and it holds for the whole family. An
    unparseable body, a missing field, an unknown version and a location
    carrying a URL will not become usable by being delivered again, so a
    consumer classifies by the type it caught and deletes the message rather
    than retrying it. Failures that *are* worth retrying — a network error, B2
    returning 5xx, a database that is down — are raised by the storage and
    inference layers under their own types; they are not built here.
    """

    code: ClassVar[str] = "invalid_message"
    permanent: ClassVar[bool] = True


class UnknownSchemaVersionError(ContractError):
    """The message declares a version that is not one this service speaks.

    Its own type rather than the base, because it is a different situation from
    a malformed message: a message from a future or foreign contract is not
    corrupt, and a consumer may want to count it apart. It is still permanent —
    redelivering it cannot teach this deployment a version it does not have.
    """

    code = "unknown_schema_version"


class JobMessage(BaseModel):
    """One event photo to process, as Events enqueues it.

    The photo is named, not carried: ``bucket`` and ``object_key`` are where the
    worker fetches it from, kept as separate fields so the allow-list check
    needs the message and nothing else. ``job_key`` is the idempotency key a
    redelivered job is recognised by, and it is conventionally
    ``evt:<event_id>/photo:<photo_id>`` — a convention this contract records and
    does not enforce, because how a key is spelled belongs to the producer, even
    though the consuming side holds a result's key to it exactly.

    ``enqueued_at`` is unix seconds, as is every time in these contracts.

    ``message_type`` is the job queue's first type: the body says it is a job, and
    the queue's dispatcher reads it as one rather than as the scan request that
    shares the queue.
    """

    model_config = ConfigDict(extra="forbid")

    message_type: Literal["job"]
    schema_version: Literal["1.0"]
    job_key: str
    event_id: str
    photo_id: str
    bucket: str
    object_key: str
    enqueued_at: int

    @field_validator("bucket", "object_key")
    @classmethod
    def _reject_url(cls, value: str) -> str:
        """The value is a bare name or key, never a location with a scheme.

        A signed URL looks legitimate inside a legitimate field, so the
        unknown-field check lets it through untouched; this is the guard that
        refuses it. A message carrying one would put credentials on the queue
        and aim the fetch at wherever the URL points.
        """
        if _URL_SCHEME in value:
            raise ValueError("must be a bare value, not a URL with a scheme")
        return value


class ScanRequestMessage(BaseModel):
    """A user asking for the photographs taken before they were registered.

    The registration path enqueues this, so it is the one message on the job queue
    this service produces for itself: the API's user is the worker's user, and the
    answer is published as a ``presence`` per photograph the user is found in —
    at the closest of that photograph's stored faces — rather than as a result.

    It names a **user and a moment, and nothing else**. There is no ``event_id``
    because the answer is not scoped to one event — the scan asks every stored
    event face whether it is this user, and a message naming an event would answer
    a question nobody asked. There is no ``job_key`` for the same reason a
    presence has none: nothing correlates with a job, and the worker must not put
    one through the ledger, which is keyed by exactly that string.

    ``requested_at`` is unix seconds, the moment the registration was recorded
    rather than the moment the scan runs, so a redelivery describes the same
    request it did the first time.
    """

    model_config = ConfigDict(extra="forbid")

    message_type: Literal["scan_request"]
    schema_version: Literal["1.0"]
    user_id: UUID
    requested_at: int


class Match(BaseModel):
    """One registered user a face in the photo resembles.

    An id and a distance, and nothing else: no name, no image, no vector. The
    distance is the index's cosine comparison — **lower is better** — and it is
    not a confidence, which dlib does not produce: calling a distance one would
    invert what it means.

    The distance is a finite number. ``float`` would also admit NaN and the
    infinities, and pydantic serialises all three to ``null`` in JSON — a body
    this contract's own :func:`parse_result_message` refuses — so a match built
    with one could not be read back once it was on the queue, after the producer
    had already recorded the job as finished. Refusing the value here is what
    keeps the two directions of the contract consistent, and it is a property of
    the wire rather than of the index: the matching stage's distances are finite
    already, because the vectors it compares are.
    """

    model_config = ConfigDict(extra="forbid")

    user_id: UUID
    distance: float = Field(allow_inf_nan=False)


class ResultMessage(BaseModel):
    """What this service publishes for one job it has finished.

    Published for every terminal outcome, including a photo with no faces and a
    photo whose faces match nobody: ``completed`` with an empty ``matches`` list
    is a result, and its absence would read as a job still in flight.

    ``status`` is ``completed`` or ``failed`` and nothing else. The database's
    own row state has a third member, ``processing``, which describes a job
    inside this service and never appears in a message — so this field does not
    reuse that enum, because a wire contract must not move when a database enum
    does.

    ``error`` is null when the status is ``completed``, and carries the
    machine-readable ``code`` of the failure when it is ``failed``. That pairing
    is the producer's obligation rather than a rule this model enforces.

    ``message_type`` is the results queue's first type: a result is one of two
    bodies on that queue, and the one that answers a job.
    """

    model_config = ConfigDict(extra="forbid")

    message_type: Literal["result"]
    schema_version: Literal["1.0"]
    job_key: str
    event_id: str
    photo_id: str
    status: Literal["completed", "failed"]
    faces_detected: int
    matches: list[Match]
    error: str | None
    processed_at: int


class PresenceMessage(BaseModel):
    """One photograph a retroactive scan found a registered user in.

    Published by the worker for a ``scan_request`` — the user registered after the
    event, so nothing in this message was ever a job: the photo was processed
    before the user existed and the match the scan found is being added to it now.
    A photograph is one message, never one per face: several of its stored faces
    resembling the same user is one finding, at the closest of them — the same
    reduction the forward path makes when it reports one entry per user per
    photograph.

    It is therefore **its own type rather than a second result**, and the consuming
    side must not put it through the result path. A result's ``job_key`` has to
    equal exactly ``evt:<event_id>/photo:<photo_id>``, so a presence could not
    carry one honestly; and a result's arrival means "this is the photo's
    authoritative set of matches", which is applied by replacing what the photo
    holds. A presence adds one match to a photo that was already completed, so it
    is not recorded in the results a photo has already been processed under, and it
    replaces nothing — a second delivery of the same presence is the same single
    match, not a set.

    ``distance`` is the scan's own cosine comparison against the photograph's
    **closest** stored face — the best of that user's faces in it, and the value
    the finding is ranked by — finite for a match's reason and named rather than
    relabelled for a match's reason: lower is better, and ``confidence`` would
    rank the other way round. ``matched_at`` is unix seconds at publication.
    ``event_id`` and ``photo_id`` are the two the photograph was indexed under,
    which is how the consumer finds the photo to attach the match to.
    """

    model_config = ConfigDict(extra="forbid")

    message_type: Literal["presence"]
    schema_version: Literal["1.0"]
    event_id: str
    photo_id: str
    user_id: UUID
    distance: float = Field(allow_inf_nan=False)
    matched_at: int


# Which model each declared type selects, per queue. The two tables are the whole
# vocabulary between them, and which table a name is in is half of what the name
# means: a result off the job queue is not a job, and reading it as one would
# answer a message that was never a job. Each table's value type is the union its
# queue's dispatcher returns, so a type cannot be filed under the wrong queue
# without the annotation above it failing.
_JOB_QUEUE_MESSAGES: Final[dict[str, type[JobMessage | ScanRequestMessage]]] = {
    "job": JobMessage,
    "scan_request": ScanRequestMessage,
}
_RESULTS_QUEUE_MESSAGES: Final[dict[str, type[ResultMessage | PresenceMessage]]] = {
    "result": ResultMessage,
    "presence": PresenceMessage,
}

# Every type this contract defines, which is what a refusal may repeat: one of
# these four strings cannot be anything but a type, where any other value under
# the key is whatever the sender chose to put there.
_MESSAGE_TYPES: Final = frozenset(_JOB_QUEUE_MESSAGES | _RESULTS_QUEUE_MESSAGES)


def parse_job_queue_message(body: str | bytes) -> JobMessage | ScanRequestMessage:
    """Read one job-queue body as the type it declares, or raise :class:`ContractError`.

    The job queue carries two types: the job Events enqueues for a photo, and the
    scan request this service enqueues for itself when a user registers. The body
    names which, and a name outside the queue's two is refused rather than guessed
    at.
    """
    return _dispatch(_JOB_QUEUE_MESSAGES, "job queue", body)


def parse_results_queue_message(body: str | bytes) -> ResultMessage | PresenceMessage:
    """Read one results-queue body as the type it declares — the other direction.

    The results queue carries what this service publishes: the result for a
    finished job, and the presence for a scan's finding. A body naming the other
    queue's type is refused here, in both directions, so neither queue can quietly
    read the other's message as one of its own.
    """
    return _dispatch(_RESULTS_QUEUE_MESSAGES, "results queue", body)


def parse_job_message(body: str | bytes) -> JobMessage:
    """Read one queue body as a job message, or raise :class:`ContractError`.

    The narrower entrance, kept for the caller that already knows what it holds —
    the worker reading the job queue today. A body declaring another type is
    refused by the model's own ``Literal`` rather than read as a job.
    """
    return _parse(JobMessage, body)


def parse_result_message(body: str | bytes) -> ResultMessage:
    """Read one queue body as a result message — the same rules, the other direction."""
    return _parse(ResultMessage, body)


def _parse(model: type[_Model], body: str | bytes) -> _Model:
    """Decode ``body`` and validate it as ``model``, or refuse it permanently."""
    return _validate(model, _decode(body))


def _dispatch(messages: dict[str, type[_Model]], queue: str, body: str | bytes) -> _Model:
    """Decode ``body``, take the model its ``message_type`` names, and validate it.

    The type selects the model, and it is read after the version for the same
    reason the version is read at all: a body is read as the type it declares, so
    one declaring the other queue's type is refused for that rather than answered
    as something it never claimed to be, and one declaring no type at all is
    refused rather than handed to whichever model would have accepted it.
    """
    payload = _decode(body)
    return _validate(_declared(payload, messages, queue), payload)


def _decode(body: str | bytes) -> dict[str, Any]:
    """``body`` as a JSON object declaring a version this service speaks, or a refusal.

    No value from the body reaches a failure. The caller text that can is bounded
    where it is built — a field name in :func:`_describe`, a version-shaped
    ``schema_version`` in :func:`_version_text`, and a type out of this module's own
    vocabulary in :func:`_declared`. Pydantic's own rendering of a validation error
    includes the input it refused, and an input here can be a base64 photo or a
    signed URL; only which fields failed and how is kept, and the underlying error
    is suppressed rather than chained so that a printed traceback does not bring it
    back.

    The version is read before anything else, so a body from a contract this
    service does not implement is reported as exactly that —
    :class:`UnknownSchemaVersionError` — rather than as a list of fields it was
    never going to have.

    A body deep enough to exhaust the decoder's stack is refused here too: it is
    as unparseable as a truncated one, and a ``RecursionError`` escaping to the
    consumer would be classified as retryable and redelivered until the redrive
    policy collected it.
    """
    try:
        payload = json.loads(body)
    except (json.JSONDecodeError, UnicodeDecodeError, RecursionError):
        raise ContractError("the message body is not JSON") from None

    if not isinstance(payload, dict):
        raise ContractError("the message body is not a JSON object")

    version = payload.get("schema_version")
    if version != SCHEMA_VERSION:
        raise UnknownSchemaVersionError(
            f"unsupported schema_version {_version_text(version)}: "
            f"this service speaks {SCHEMA_VERSION!r}"
        )

    return payload


def _declared(
    payload: Mapping[str, Any], messages: Mapping[str, type[_Model]], queue: str
) -> type[_Model]:
    """The model ``payload`` declares, or a refusal that quotes nothing it chose.

    A message type is a fixed vocabulary of four names, so the one piece of caller
    text that may be repeated here is a name *inside* it — which is what a body
    declaring the other queue's type gets, because the name is the whole
    diagnostic and it cannot be anything but a type. A value outside the vocabulary
    gets no such treatment: it is a payload wearing the field's name, so the field
    is named and the value is not repeated, however short it is.
    """
    declared = payload.get("message_type")
    if declared is None:
        raise ContractError("message_type is required: a body is read as the type it declares")
    if not isinstance(declared, str) or declared not in _MESSAGE_TYPES:
        raise ContractError(
            f"message_type is not one of the types this queue carries, "
            f"{_types_text(messages)}, and a value outside that vocabulary is a payload "
            f"in the field's place rather than a type this contract defines"
        )
    if declared not in messages:
        raise ContractError(
            f"message_type {declared!r} is not one the {queue} carries: it carries "
            f"{_types_text(messages)}"
        )
    return messages[declared]


def _validate(model: type[_Model], payload: Mapping[str, Any]) -> _Model:
    """``payload`` as ``model``, or a failure that says which fields failed and how."""
    try:
        return model.model_validate(payload)
    except ValidationError as exc:
        raise ContractError(
            f"{model.__name__} does not match the contract: {_describe(exc)}"
        ) from None


def _types_text(messages: Mapping[str, type[BaseModel]]) -> str:
    """A queue's types, as the fixed names they are — never anything a sender wrote."""
    return ", ".join(repr(name) for name in messages)


def _bounded(value: str, limit: int) -> str:
    """``value``, cut at ``limit`` characters and marked when it was cut."""
    return value if len(value) <= limit else f"{value[:limit]}..."


def _version_text(version: object) -> str:
    """The declared version, quoted only when it is one.

    A version is what an operator needs to read when a producer deploys a
    contract this service cannot understand, so ``1.0``, ``v3.1`` and
    ``1.2.0-rc1`` are quoted whole — truncated to :data:`_MAX_VERSION_ECHO`
    characters only so an absurd number cannot make the failure long. Everything
    else is named and not shown: another JSON shape, or a string that is not a
    version, because the field's name says nothing about what a sender put in it
    and a URL can carry credentials before any cap would bite.
    """
    if version is None:
        return "none"
    if not isinstance(version, str):
        return f"a JSON {type(version).__name__}"
    if not _VERSION.fullmatch(version):
        return "a string that is not a version"
    return repr(_bounded(version, _MAX_VERSION_ECHO))


def _field_path(loc: tuple[int | str, ...]) -> str:
    """The failing field's path, with every step of it bounded.

    For an extra field pydantic puts the sender's own key into ``loc``, so these
    steps are caller text in the same way a value is — except that one of them
    can be any length at all. Each is cut to :data:`_MAX_FIELD_NAME`, since a
    name longer than that is a payload wearing a field's name.
    """
    return ".".join(_bounded(str(step), _MAX_FIELD_NAME) for step in loc) or "<body>"


def _describe(exc: ValidationError) -> str:
    """Which fields failed and how — never what they held.

    The location and the message are all a caller acts on. ``input`` and ``ctx``
    hold the offending value itself and are not read; the locations are bounded
    by :func:`_field_path`, and how many of them are listed and how long the
    sentence gets are bounded here, so a body full of long keys cannot add up to
    itself. Pydantic's messages are templates over the failure rather than the
    value — the one character they can quote is the one that stopped a UUID
    parsing, in the ``uuid_parsing`` message.
    """
    errors = exc.errors()
    described = "; ".join(
        f"{_field_path(error['loc'])}: {error['msg']}" for error in errors[:_MAX_DESCRIBED_FIELDS]
    )
    if len(errors) > _MAX_DESCRIBED_FIELDS:
        described = f"{described}; and {len(errors) - _MAX_DESCRIBED_FIELDS} more"
    return _bounded(described, _MAX_DESCRIPTION)
