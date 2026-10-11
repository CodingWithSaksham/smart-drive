"""Versioned queue-message contracts — the wire layer of the asynchronous pipeline.

What travels over SQS, and only that: the job Events enqueues for this service,
and the result this service publishes back. The HTTP layer's bodies live in
``api/schemas``; nothing here imports a route, a database model or a storage
client, and no route imports this.

Two rules shape the job message. It carries an **object location**, never the
photo: no bytes, no crop, no embedding, no credential, no signed URL. And the
location is two plain fields, ``bucket`` and ``object_key``, so the configured
``s3_allowed_buckets`` allow-list applies to the message alone instead of to a
location that would have to be parsed first.

The result is published for every terminal outcome — a photo with no faces and a
photo whose faces match nobody both produce a ``completed`` message with an
empty ``matches`` list — so Events can tell "processed, nothing found" apart
from "still pending". Its score is a ``distance``: lower is better, and nothing
here relabels one as a ``confidence``, which would rank the other way round.

Every field of every message is required: ``matches`` may be empty and ``error``
may be null, but neither may be absent, so a consumer reads a field without
first asking whether the producer sent it.

Both directions are parsed through :func:`parse_job_message` and
:func:`parse_result_message`, which raise :class:`ContractError` — and every
contract failure is **permanent**. An unparseable body, a missing field, an
unknown version and a location carrying a URL will none of them succeed on a
retry, so a consumer classifies by the type it caught and deletes the message.
The transient half of that taxonomy belongs to the storage and inference layers,
and combining the two is the consumer's job.

The Events service does not exist yet: nothing produces a job or consumes a
result, so this contract is asserted against the fixtures in
``schemas/fixtures`` rather than round-tripped with a peer.
"""

from __future__ import annotations

import json
from typing import ClassVar, Final, Literal, TypeVar

# Runtime import on purpose: pydantic resolves a model's annotations when it
# validates, so `UUID` in a type-checking block would leave `user_id` an
# unresolved forward reference and the first parse would raise PydanticUserError.
from uuid import UUID  # noqa: TC003

from pydantic import BaseModel, ConfigDict, ValidationError, field_validator

# The version both messages declare. Each model spells it as a `Literal`, which
# is what a checker reads, and every fixture is asserted against this name — so
# bumping one without the other fails the suite rather than shipping.
SCHEMA_VERSION: Final = "1.0"

# The one thing a bare bucket name or object key cannot carry. A signed URL is a
# legitimate-looking value inside a legitimate field — the unknown-field check
# passes it straight through — so it is checked for on its own.
_URL_SCHEME = "://"

# How much of a string `schema_version` a failure may quote back. The sender
# chooses what sits in that field, so the echo is bounded: long enough that an
# operator can recognise a version during a rolling deploy, short enough that
# nothing can ride out through it.
_MAX_VERSION_ECHO = 64

_Model = TypeVar("_Model", bound=BaseModel)


class ContractError(Exception):
    """Base of every failure these contracts report.

    ``code`` is the stable, machine-readable name a consumer records — it is
    what a terminal ``failed`` result carries in its ``error`` field — and the
    message is for a human and is never parsed. Neither carries the body: an
    offending body can be base64 image bytes or a signed URL. The one caller
    value that reaches a failure is a string ``schema_version``, and only its
    first :data:`_MAX_VERSION_ECHO` characters; a ``schema_version`` of any
    other shape is named by its type and never shown.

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
    does not enforce, because how a key is spelled belongs to the producer.

    ``enqueued_at`` is unix seconds, as is every time in these contracts.
    """

    model_config = ConfigDict(extra="forbid")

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


class Match(BaseModel):
    """One registered user a face in the photo resembles.

    An id and a distance, and nothing else: no name, no image, no vector. The
    distance is the index's cosine comparison — **lower is better** — and it is
    not a confidence, which dlib does not produce: calling a distance one would
    invert what it means.
    """

    model_config = ConfigDict(extra="forbid")

    user_id: UUID
    distance: float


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
    """

    model_config = ConfigDict(extra="forbid")

    schema_version: Literal["1.0"]
    job_key: str
    event_id: str
    photo_id: str
    status: Literal["completed", "failed"]
    faces_detected: int
    matches: list[Match]
    error: str | None
    processed_at: int


def parse_job_message(body: str | bytes) -> JobMessage:
    """Read one queue body as a job message, or raise :class:`ContractError`.

    The version is read before the rest of the message, so a body from a
    contract this service does not implement is reported as exactly that —
    :class:`UnknownSchemaVersionError` — rather than as a list of fields it was
    never going to have.
    """
    return _parse(JobMessage, body)


def parse_result_message(body: str | bytes) -> ResultMessage:
    """Read one queue body as a result message — the same rules, the other direction."""
    return _parse(ResultMessage, body)


def _parse(model: type[_Model], body: str | bytes) -> _Model:
    """Decode ``body`` and validate it as ``model``, or refuse it permanently.

    No value from the body reaches a failure, with the single bounded exception
    of a string ``schema_version`` (see :func:`_version_text`). Pydantic's own
    rendering of a validation error includes the input it refused, and an input
    here can be a base64 photo or a signed URL; only which fields failed and how
    is kept, and the underlying error is suppressed rather than chained so that a
    printed traceback does not bring it back.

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

    try:
        return model.model_validate(payload)
    except ValidationError as exc:
        raise ContractError(
            f"{model.__name__} does not match the contract: {_describe(exc)}"
        ) from None


def _version_text(version: object) -> str:
    """The declared version, as much of it as may safely be repeated.

    A string is quoted, truncated to :data:`_MAX_VERSION_ECHO` characters: a
    version is what an operator needs when a producer deploys a contract this
    service cannot read, and a version is short — so a long value here is a
    payload being smuggled through the field. Any other JSON shape is named by
    its type and not shown at all, because the field's name says nothing about
    what a sender put in it.
    """
    if version is None:
        return "none"
    if isinstance(version, str):
        return repr(version[:_MAX_VERSION_ECHO])
    return f"a JSON {type(version).__name__}"


def _describe(exc: ValidationError) -> str:
    """Which fields failed and how — never what they held.

    The location and the message are all a caller acts on. ``input`` and ``ctx``
    hold the offending value itself and are not read. Pydantic's messages are
    templates over the failure rather than the value — the one character they
    can quote is the one that stopped a UUID parsing, in the ``uuid_parsing``
    message — so a body's photo, URL or vector does not come through here.
    """
    return "; ".join(
        f"{'.'.join(str(part) for part in error['loc']) or '<body>'}: {error['msg']}"
        for error in exc.errors()
    )
