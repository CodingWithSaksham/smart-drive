"""Contract tests for the queue messages in ``schemas.messages``.

Every payload here is a file under ``schemas/fixtures/`` — the same files
``docs/contracts.md`` quotes — so a rule the documentation states and a rule
these tests assert are one rule, written once. The check at the end of the
module fails if a fixture exists that no case reads, so a case cannot be
documented and left unasserted. The one body that is not a fixture is the one
that is not JSON: no JSON file can carry it.

Nothing here touches a queue, a database or a network: a contract is a shape,
and the shapes are the files. The Events service that produces jobs and consumes
results does not exist yet, so there is no peer to round-trip against; the
fixtures carry that weight instead.
"""

from __future__ import annotations

import json
from pathlib import Path
from typing import TYPE_CHECKING, Any, NamedTuple, get_args

import pytest
from pydantic import BaseModel

from schemas.messages import (
    SCHEMA_VERSION,
    ContractError,
    JobMessage,
    Match,
    ResultMessage,
    UnknownSchemaVersionError,
    parse_job_message,
    parse_result_message,
)

if TYPE_CHECKING:
    from collections.abc import Callable, Iterator

pytestmark = pytest.mark.unit

_FIXTURES = Path(__file__).resolve().parents[2] / "schemas" / "fixtures"

# A body that is not JSON at all, truncated mid-object. Deliberately not a
# fixture: a file that is not JSON has no place in a directory of JSON fixtures,
# and the repository's `check-json` hook would be right to refuse it.
_NOT_JSON_BODY = '{"schema_version": "1.0", "job_key": "evt:5f0c1f2e-9a4b-4c3d-8e7f-1a2b3c4d5e6f'

# Fixtures that demonstrate a message the contract accepts.
_VALID = (
    "job_valid.json",
    "result_valid.json",
    "result_valid_no_matches.json",
)


class _Refusal(NamedTuple):
    """One invalid fixture: how to read it, why it fails, and what that proves."""

    parse: Callable[[str], BaseModel]
    error: type[ContractError]
    # A phrase the failure must contain, so a fixture cannot start failing for
    # some other reason and still pass this table.
    mentions: str
    reason: str


# fixture → the case it demonstrates. One fixture per case, named for what it
# shows; the reason is the sentence ``docs/contracts.md`` gives for it.
_REFUSALS: dict[str, _Refusal] = {
    "job_missing_event_id.json": _Refusal(
        parse_job_message,
        ContractError,
        "event_id",
        "event_id is required, so a result can be correlated with the event it answers",
    ),
    "job_missing_photo_id.json": _Refusal(
        parse_job_message,
        ContractError,
        "photo_id",
        "photo_id is required, to say which photo of the event was processed",
    ),
    "job_missing_job_key.json": _Refusal(
        parse_job_message,
        ContractError,
        "job_key",
        "job_key is required; it is the job's idempotency key",
    ),
    "job_missing_bucket.json": _Refusal(
        parse_job_message,
        ContractError,
        "bucket",
        "the location is two separate required fields, and bucket is absent",
    ),
    "job_missing_object_key.json": _Refusal(
        parse_job_message,
        ContractError,
        "object_key",
        "the location is two separate required fields, and object_key is absent",
    ),
    "job_unknown_version.json": _Refusal(
        parse_job_message,
        UnknownSchemaVersionError,
        "2.0",
        "schema_version names a contract this service does not implement",
    ),
    "job_signed_url_in_bucket.json": _Refusal(
        parse_job_message,
        ContractError,
        "bucket",
        "bucket is a bare name, not a URL; a URL living inside a legitimate field is "
        "what the unknown-field check cannot catch",
    ),
    "job_signed_url_in_object_key.json": _Refusal(
        parse_job_message,
        ContractError,
        "object_key",
        "object_key is a bare key, not a presigned URL carrying a signature and credentials",
    ),
    "job_base64_image.json": _Refusal(
        parse_job_message,
        ContractError,
        "image_base64",
        "the body carries the photo itself in an extra field; a job carries a location "
        "and nothing else",
    ),
    "job_not_an_object.json": _Refusal(
        parse_job_message,
        ContractError,
        "JSON object",
        "the body is valid JSON but not an object; this contract is one message, not a batch",
    ),
    "result_processing_status.json": _Refusal(
        parse_result_message,
        ContractError,
        "status",
        "processing is a database row state; a message is completed or failed, never in flight",
    ),
}

# Sensitive fixtures → the field whose value must never come back out of a
# failure. The value is read from the fixture, so the test needs no copy of it.
_NEVER_ECHOED = {
    "job_base64_image.json": "image_base64",
    "job_signed_url_in_bucket.json": "bucket",
    "job_signed_url_in_object_key.json": "object_key",
}


def _read(name: str) -> str:
    """The fixture as the text a queue body would hold."""
    return (_FIXTURES / name).read_text(encoding="utf-8")


def _load(name: str) -> Any:
    """The fixture parsed — not always an object, which is one fixture's point."""
    return json.loads(_read(name))


def _field_names(model: type[BaseModel]) -> set[str]:
    """Every field name in ``model``, including those of the models it nests."""
    names = set(model.model_fields)
    for field in model.model_fields.values():
        for nested in _nested_models(field.annotation):
            names |= _field_names(nested)
    return names


def _nested_models(annotation: Any) -> Iterator[type[BaseModel]]:
    for candidate in (annotation, *get_args(annotation)):
        if isinstance(candidate, type) and issubclass(candidate, BaseModel):
            yield candidate


def _json_keys(value: Any) -> Iterator[str]:
    """Every key in ``value``, however deeply it is nested."""
    if isinstance(value, dict):
        for key, item in value.items():
            yield key
            yield from _json_keys(item)
    elif isinstance(value, list):
        for item in value:
            yield from _json_keys(item)


# ── The valid messages ────────────────────────────────────────────────────────


def test_the_valid_job_fixture_parses() -> None:
    """The sample job message is the contract's happy path, field by field."""
    payload = _load("job_valid.json")

    job = parse_job_message(_read("job_valid.json"))

    assert job.schema_version == SCHEMA_VERSION
    assert job.job_key == payload["job_key"]
    assert job.event_id == payload["event_id"]
    assert job.photo_id == payload["photo_id"]
    assert job.bucket == payload["bucket"]
    assert job.object_key == payload["object_key"]
    assert job.enqueued_at == payload["enqueued_at"]
    # The key's shape is the producer's convention rather than a rule of this
    # contract; the fixture shows it so a reader sees what it looks like.
    assert job.job_key == f"evt:{job.event_id}/photo:{job.photo_id}"


def test_the_valid_result_fixture_parses_and_answers_the_job() -> None:
    """The sample result message parses, and names the job it answers."""
    payload = _load("result_valid.json")
    job = parse_job_message(_read("job_valid.json"))

    result = parse_result_message(_read("result_valid.json"))

    assert result.schema_version == SCHEMA_VERSION
    assert (result.job_key, result.event_id, result.photo_id) == (
        job.job_key,
        job.event_id,
        job.photo_id,
    )
    assert result.status == "completed"
    assert result.faces_detected == payload["faces_detected"]
    assert result.error is None
    assert [str(match.user_id) for match in result.matches] == [
        match["user_id"] for match in payload["matches"]
    ]
    assert [match.distance for match in result.matches] == [0.18, 0.42]
    # Ascending: the best match is first, which is what lower-is-better means.
    assert result.matches[0].distance < result.matches[1].distance


def test_a_completed_result_with_no_matches_is_valid() -> None:
    """Zero faces and zero matches is a normal outcome, not an error.

    Events has to tell it apart from "still pending", which is why this message
    is published at all instead of being skipped.
    """
    result = parse_result_message(_read("result_valid_no_matches.json"))

    assert result.status == "completed"
    assert result.faces_detected == 0
    assert result.matches == []
    assert result.error is None


def test_every_field_of_every_message_is_required() -> None:
    """A message is a fixed shape: a nullable field is still a present field.

    ``matches`` may be empty and ``error`` may be null, but neither may be
    absent, so a consumer reads a field without first asking whether it is
    there, and a producer that leaves one out is told rather than defaulted.
    """
    for model in (JobMessage, ResultMessage, Match):
        for name, field in model.model_fields.items():
            assert field.is_required(), f"{model.__name__}.{name}"


# ── The refused messages ──────────────────────────────────────────────────────


@pytest.mark.parametrize("name", _REFUSALS)
def test_an_invalid_fixture_is_refused_for_its_own_reason(name: str) -> None:
    """Each invalid fixture fails for the reason its case documents."""
    case = _REFUSALS[name]

    with pytest.raises(case.error) as raised:
        case.parse(_read(name))

    assert case.mentions in str(raised.value), case.reason
    assert raised.value.permanent is True, "every contract failure is permanent"


def test_an_unknown_schema_version_is_a_permanent_failure_of_its_own_type() -> None:
    """A version this service does not speak cannot be fixed by retrying it.

    It is not "a malformed message": it is a message from a contract this
    deployment does not implement, and a consumer may want to say so in its log
    or its metric. The type carries that distinction; ``permanent`` still holds.
    """
    with pytest.raises(UnknownSchemaVersionError) as raised:
        parse_job_message(_read("job_unknown_version.json"))

    assert raised.value.code == "unknown_schema_version"
    assert raised.value.permanent is True
    assert isinstance(raised.value, ContractError), "one family, for a broad catch"


def test_a_missing_schema_version_is_unknown_rather_than_malformed() -> None:
    """The version is read before the rest, so a body without one is unknown."""
    payload = _load("job_valid.json")
    del payload["schema_version"]

    with pytest.raises(UnknownSchemaVersionError):
        parse_job_message(json.dumps(payload))


def test_the_contract_failure_family_is_permanent() -> None:
    """``permanent`` is on the type, so the consumer needs no lookup table."""
    assert ContractError.permanent is True
    assert UnknownSchemaVersionError.permanent is True


@pytest.mark.parametrize(
    ("path", "extra"),
    [
        pytest.param((), {"confidence": 0.97}, id="at-the-top-level"),
        pytest.param(("matches", 0), {"embedding": [0.5] * 128}, id="inside-a-match"),
    ],
)
def test_an_unknown_field_is_refused(path: tuple[str | int, ...], extra: dict[str, Any]) -> None:
    """``extra="forbid"`` is what keeps a photo, a vector or a renamed score out.

    The guard sits on every model, not only the outermost one: a match that
    carries an embedding is a body this service must not accept quietly.
    """
    payload = _load("result_valid.json")
    node = payload
    for step in path:
        node = node[step]
    node |= extra

    with pytest.raises(ContractError) as raised:
        parse_result_message(json.dumps(payload))

    assert next(iter(extra)) in str(raised.value)


# ── distance, and the name it must never be given ────────────────────────────


def test_the_score_is_a_distance_and_never_a_confidence() -> None:
    """#15 and #25: lower-is-better stays lower-is-better.

    A distance and a confidence rank in opposite directions, so relabelling one
    as the other inverts every match a consumer reads. Both halves are
    asserted: ``distance`` is there, ``confidence`` appears nowhere — not as a
    field, not in a nested model, not in a fixture — and a match carries those
    two fields and nothing else.
    """
    assert set(Match.model_fields) == {"user_id", "distance"}

    for model in (JobMessage, ResultMessage, Match):
        assert "confidence" not in _field_names(model)

    assert "distance" in set(_json_keys(_load("result_valid.json")))
    for name in (*_VALID, *_REFUSALS):
        assert "confidence" not in set(_json_keys(_load(name))), name


# ── what a failure may never carry ────────────────────────────────────────────


@pytest.mark.parametrize("name", _NEVER_ECHOED)
def test_a_refusal_never_echoes_the_offending_value(name: str) -> None:
    """A body can hold a photo or a signed URL; the failure must not carry it back.

    Pydantic echoes the input it refused in its own rendering of an error, so
    the model layer's error is described and dropped rather than passed on —
    otherwise a base64 photo, or a URL with its signature and credentials, ends
    up wherever the consumer logs the failure. Suppressing the context keeps it
    out of a printed exception chain as well.
    """
    body = _read(name)
    secret = _load(name)[_NEVER_ECHOED[name]]

    with pytest.raises(ContractError) as raised:
        parse_job_message(body)

    assert secret not in str(raised.value)
    assert secret not in repr(raised.value)
    assert raised.value.__suppress_context__ is True


def test_a_body_that_is_not_json_is_refused_without_being_echoed() -> None:
    """``json.JSONDecodeError`` holds the whole document, so it is not chained either."""
    with pytest.raises(ContractError) as raised:
        parse_job_message(_NOT_JSON_BODY)

    assert "5f0c1f2e" not in str(raised.value)
    assert raised.value.__cause__ is None
    assert raised.value.__suppress_context__ is True
    assert raised.value.permanent is True


# ── the fixtures and this module stay in step ─────────────────────────────────


def test_every_fixture_is_asserted_by_this_module() -> None:
    """A fixture nothing reads is a claim nothing checks — and the reverse."""
    on_disk = {path.name for path in _FIXTURES.glob("*.json")}

    assert on_disk == set(_VALID) | set(_REFUSALS)
    assert set(_NEVER_ECHOED) <= set(_REFUSALS), "an echo case is also a refusal case"
