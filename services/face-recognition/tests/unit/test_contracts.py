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
from math import inf, nan
from pathlib import Path
from typing import TYPE_CHECKING, Any, NamedTuple, get_args
from uuid import UUID

import pytest
from pydantic import BaseModel, ValidationError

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
    "result_valid_nobody_matched.json",
)

# A failure is a sentence about the message, not a copy of it. Caller text
# reaches one only as a field name or a version-shaped `schema_version`, both
# bounded in the module; anything approaching this length means something came
# out whole — a body, a key, or a key's worth of image.
_MAX_FAILURE_LENGTH = 512

# The image that `job_base64_image.json` carries, reused as a *field name*: a
# key is caller text too, and a name is a shorter walk to the same leak.
_BASE64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="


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
    # The phrase each URL row must produce is the rejection's own wording, not
    # the field's name: a merely missing `bucket` also names `bucket`.
    "job_signed_url_in_bucket.json": _Refusal(
        parse_job_message,
        ContractError,
        "must be a bare value",
        "bucket is a bare name, not a URL; a URL living inside a legitimate field is "
        "what the unknown-field check cannot catch",
    ),
    "job_signed_url_in_object_key.json": _Refusal(
        parse_job_message,
        ContractError,
        "must be a bare value",
        "object_key is a bare key, not a presigned URL carrying a signature and credentials",
    ),
    "job_version_is_an_object.json": _Refusal(
        parse_job_message,
        UnknownSchemaVersionError,
        "a JSON dict",
        "schema_version is an object carrying image bytes; a value of the wrong shape is "
        "named by its type and never shown",
    ),
    "job_signed_url_in_schema_version.json": _Refusal(
        parse_job_message,
        UnknownSchemaVersionError,
        "a string that is not a version",
        "schema_version is a presigned URL: the echo admits a version and nothing else, "
        "so a URL is named rather than quoted — a length cap would still carry "
        "credentials that sit early in the value",
    ),
    # The phrase names the failure, not the sender's key: a key is caller text,
    # and that a short one is reported at all is asserted on its own below.
    "job_base64_image.json": _Refusal(
        parse_job_message,
        ContractError,
        "Extra inputs are not permitted",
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

# Sensitive fixtures → the path to the caller's value in them, which must never
# come back out of a failure. The value is read from the fixture, so no test
# holds a copy of it. `schema_version` is on the list because the failure for an
# unrecognised version is the one that quotes a caller value, and a field is
# whatever the sender put there whatever its name suggests.
_NEVER_ECHOED = {
    "job_base64_image.json": "image_base64",
    "job_signed_url_in_bucket.json": "bucket",
    "job_signed_url_in_object_key.json": "object_key",
    "job_version_is_an_object.json": "schema_version.image_base64",
    "job_signed_url_in_schema_version.json": "schema_version",
}


def _read(name: str) -> str:
    """The fixture as the text a queue body would hold."""
    return (_FIXTURES / name).read_text(encoding="utf-8")


def _load(name: str) -> Any:
    """The fixture parsed — not always an object, which is one fixture's point."""
    return json.loads(_read(name))


def _secret(name: str) -> str:
    """The caller's value in ``name``'s fixture, found by the path in the table."""
    node = _load(name)
    for step in _NEVER_ECHOED[name].split("."):
        node = node[step]
    assert isinstance(node, str), f"{name}'s secret has to be a string to be searched for"
    return node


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


@pytest.mark.parametrize(
    ("name", "faces_detected"),
    [
        pytest.param("result_valid_no_matches.json", 0, id="no-faces"),
        pytest.param("result_valid_nobody_matched.json", 2, id="faces-nobody-matched"),
    ],
)
def test_a_completed_result_with_no_matches_is_valid(name: str, faces_detected: int) -> None:
    """Zero faces and zero matches is a normal outcome, not an error.

    Both shapes are results: a photo with no faces in it at all, and a photo
    whose faces matched nobody. Events has to tell them apart from "still
    pending", which is why this message is published at all rather than skipped.
    """
    result = parse_result_message(_read(name))

    assert result.status == "completed"
    assert result.faces_detected == faces_detected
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


@pytest.mark.parametrize("value", [nan, inf, -inf], ids=["nan", "inf", "-inf"])
def test_a_non_finite_distance_is_refused(value: float) -> None:
    """A distance is a number, and the three floats that are not one are refused.

    ``float`` admits NaN and both infinities, and pydantic serialises all three
    to ``null`` in JSON — so a match built with one would publish a body this
    contract's own parser rejects, and the failure would land on the far side of
    the consumer: the result is on the queue, the input message has been
    acknowledged, Events refuses the body as a contract failure, and the job
    produces nothing usable with nobody told. Refusing the value where it enters
    is what keeps the contract's two directions consistent with each other.
    """
    with pytest.raises(ValidationError):
        Match(user_id=UUID(int=1), distance=value)


@pytest.mark.parametrize("value", [None, nan, inf], ids=["null", "NaN", "Infinity"])
def test_a_distance_that_is_not_a_number_is_refused_in_a_body(value: Any) -> None:
    """The three spellings a distance without a number reaches a body in, all refused.

    This is the receiving half of the rule above. ``null`` is what pydantic
    serialised a NaN to — the body a producer that had let one through would
    have published — while ``NaN`` and ``Infinity`` are what Python's decoder
    accepts as numbers although JSON defines neither, so a body written by hand
    or by another producer can carry them. All three are refused rather than
    read as a distance, which is what a consumer ranks by.
    """
    payload = _load("result_valid.json")
    payload["matches"][0]["distance"] = value

    with pytest.raises(ContractError) as raised:
        parse_result_message(json.dumps(payload))

    assert "distance" in str(raised.value)


# ── what a failure may never carry ────────────────────────────────────────────


@pytest.mark.parametrize("name", _NEVER_ECHOED)
def test_a_refusal_never_echoes_the_offending_value(name: str) -> None:
    """A body can hold a photo or a signed URL; the failure must not carry it back.

    Pydantic echoes the input it refused in its own rendering of an error, and
    the version branch is handed whatever the sender put under that key, so
    neither may repeat a value: a base64 photo, or a URL with its signature and
    credentials, otherwise ends up wherever the consumer logs the failure. The
    length bound is the half that catches a *partial* echo — a failure is a
    sentence about the message, and the only caller text it repeats is a bounded
    field name and a version-shaped version.
    """
    with pytest.raises(ContractError) as raised:
        parse_job_message(_read(name))

    text = str(raised.value)
    secret = _secret(name)
    assert secret not in text
    assert secret not in repr(raised.value)
    assert len(text) < _MAX_FAILURE_LENGTH


def test_a_validation_failure_suppresses_the_pydantic_error() -> None:
    """The wrap is `from None`, so the pydantic error is not left in the chain.

    Pydantic's own rendering echoes the input it refused, so an error that
    chained it would print a base64 photo out of a `logging.exception`.
    """
    with pytest.raises(ContractError) as raised:
        parse_job_message(_read("job_base64_image.json"))

    assert raised.value.__cause__ is None
    assert raised.value.__suppress_context__ is True


@pytest.mark.parametrize(
    "version", ["1.1", "2.0", "10", "v3.1", "1.2.0-rc1", "1.0.0+build7", "2.0.1-beta.3"]
)
def test_a_version_shaped_string_is_echoed_whole(version: str) -> None:
    """A wrong version during a rolling deploy is what an operator needs to read.

    Every shape a release can put in this field stays readable — the echo is
    gated on the value being a version, not on its length.
    """
    payload = _load("job_valid.json") | {"schema_version": version}

    with pytest.raises(UnknownSchemaVersionError) as raised:
        parse_job_message(json.dumps(payload))

    assert version in str(raised.value)


def test_a_credential_bearing_version_is_not_echoed_at_all() -> None:
    """A cap shrinks a leak whose size the sender chooses; the shape gate removes it.

    This value is *shorter* than any cap worth having, so truncation cannot be
    what keeps the password out — only refusing to quote a non-version can.
    """
    version = "https://user:s3cr3t-p4ssword@example.test/1.0"
    payload = _load("job_valid.json") | {"schema_version": version}

    with pytest.raises(UnknownSchemaVersionError) as raised:
        parse_job_message(json.dumps(payload))

    text = str(raised.value)
    assert "s3cr3t-p4ssword" not in text
    assert version not in text
    assert len(text) < _MAX_FAILURE_LENGTH


def test_a_version_shaped_number_is_bounded_too() -> None:
    """The shape gate admits a version; the cap keeps an absurd one from being long."""
    version = "1." + "0" * 200_000
    payload = _load("job_valid.json") | {"schema_version": version}

    with pytest.raises(UnknownSchemaVersionError) as raised:
        parse_job_message(json.dumps(payload))

    text = str(raised.value)
    assert version not in text
    assert len(text) < _MAX_FAILURE_LENGTH, f"the failure is {len(text)} characters"


@pytest.mark.parametrize(
    ("path", "key"),
    [
        pytest.param((), "A" * 5_000, id="top-level-five-thousand-character-key"),
        pytest.param((), _BASE64, id="top-level-image-as-a-key"),
        pytest.param(("matches", 0), "Z" * 3_000, id="inside-a-match-three-thousand"),
    ],
)
def test_an_extra_field_cannot_smuggle_a_payload_through_its_name(
    path: tuple[str | int, ...], key: str
) -> None:
    """An extra field is reported by the name the sender chose, and a name is caller text.

    A five-thousand-character key is not a field name, it is a payload: the
    failure would carry it — or an entire base64 image — out to whatever logs the
    message, which is the same leak as a value echoed whole, reached through the
    one part of a failure that is built by hand.
    """
    payload = _load("result_valid.json")
    node = payload
    for step in path:
        node = node[step]
    node[key] = 1

    with pytest.raises(ContractError) as raised:
        parse_result_message(json.dumps(payload))

    text = str(raised.value)
    assert len(text) < _MAX_FAILURE_LENGTH, f"the failure is {len(text)} characters"
    assert key not in text
    # The whole sentence being short is not enough on its own: a bound on the
    # total would still repeat the first couple of hundred characters of a long
    # key, so what comes back is a *name* — cut at a short cap — or nothing.
    assert key[:64] not in text


def test_many_extra_fields_cannot_add_up_to_a_body() -> None:
    """Each reported name is bounded, and so is how many of them are listed.

    The count is the observable: fifty bad keys are reported as three and a
    number, so the sentence cannot be swollen one name at a time — and the
    number is what says the rest were seen rather than missed.
    """
    payload = _load("result_valid.json") | {f"{'K' * 3_000}{index}": 1 for index in range(50)}

    with pytest.raises(ContractError) as raised:
        parse_result_message(json.dumps(payload))

    text = str(raised.value)
    assert len(text) < _MAX_FAILURE_LENGTH, f"the failure is {len(text)} characters"
    assert "K" * 3_000 not in text
    assert "and 47 more" in text


def test_a_long_sentence_is_cut_at_its_own_bound() -> None:
    """The sentence has a bound of its own, and the cut is marked.

    Three malformed ids deep enough in `matches` to give long paths produce a
    sentence past the bound with every *name* in it well under its own — so a
    marked cut here can only be the sentence's bound biting, and without it the
    last entry would be reported whole.
    """
    payload = _load("result_valid.json")
    payload["matches"] = [
        {
            "user_id": "not-a-uuid" if index in (999, 1000, 1001) else str(UUID(int=index)),
            "distance": 0.1,
        }
        for index in range(1002)
    ]

    with pytest.raises(ContractError) as raised:
        parse_result_message(json.dumps(payload))

    text = str(raised.value)
    assert len(text) < _MAX_FAILURE_LENGTH, f"the failure is {len(text)} characters"
    assert "matches.1001.user_id" in text, "the third failing path is listed"
    assert text.endswith("..."), "the sentence is cut once, mid-message, and marked"


def test_an_extra_field_is_named_when_the_name_is_a_name() -> None:
    """The bound must not cost the diagnostic: a short key is still reported."""
    payload = _load("result_valid.json") | {"image_base64": _BASE64}

    with pytest.raises(ContractError) as raised:
        parse_result_message(json.dumps(payload))

    text = str(raised.value)
    assert "image_base64" in text
    assert _BASE64 not in text
    assert len(text) < _MAX_FAILURE_LENGTH


def test_a_pathologically_nested_body_is_refused_like_any_other() -> None:
    """Deep nesting exhausts the decoder's stack, and that is still a refusal.

    A consumer classifies by catching `ContractError`; a `RecursionError` that
    escaped here would be retried instead, until the redrive policy collected
    the message.
    """
    with pytest.raises(ContractError) as raised:
        parse_job_message("[" * 200_000 + "]" * 200_000)

    assert raised.value.permanent is True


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
