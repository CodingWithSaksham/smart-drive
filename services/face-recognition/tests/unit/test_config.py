"""Tests for the service configuration.

Every value a setting needs is passed explicitly, so these tests run with no
database, no queue and no object storage.
"""

from __future__ import annotations

import json
import re
from pathlib import Path

import pytest
from pydantic import PostgresDsn, SecretStr, ValidationError

from config import Config

pytestmark = pytest.mark.unit

# The service directory: the files below are the ones a deployment is handed,
# and what they say is as much a part of this service as its defaults are.
_SERVICE_ROOT = Path(__file__).resolve().parents[2]

# dlib's own face-recognition tolerance, and the metric it is a distance in.
# dlib's encoder compares un-normalised 128-d vectors by L2 (Euclidean)
# distance, and 0.6 is the figure the library documents for that comparison.
_DLIB_L2_TOLERANCE = 0.6

# The cosine distance at which a box of `tests/data/sample_face.jpg` that holds
# no face reads as that photo's face. Measured rather than assumed: embedding a
# 6x6 grid of boxes that do not overlap the detected face gives 0.108-0.153
# cosine from the photo's real face (30 boxes, all of them above this figure),
# while unrelated unit vectors start at 0.75. This is the smallest of them, and
# it is the bar a cosine tolerance has to sit under: at or above it, a wall
# patch is a match. Recording the measurement here is the point — the shipped
# number's justification is a distance on this fixture, not a conversion.
_MEASURED_IMPOSTOR_FLOOR_COSINE = 0.108


def _shipped_tolerance() -> float:
    """The tolerance the two shipped local-development files carry.

    Both are read, and they must agree: `docker-compose.yml` fills
    `MATCH_MAX_DISTANCE` in from its own default and `.env.example` documents
    the same setting for a host run, so two different numbers would mean the two
    local runs of one service match different people. The regexes are anchored
    on the setting's name rather than on a line number, so a reflowed comment
    does not move what this reads.
    """
    env_example = (_SERVICE_ROOT / ".env.example").read_text(encoding="utf-8")
    compose = (_SERVICE_ROOT / "docker-compose.yml").read_text(encoding="utf-8")

    documented = re.search(r"^MATCH_MAX_DISTANCE=(\S+)$", env_example, re.MULTILINE)
    defaulted = re.search(r"MATCH_MAX_DISTANCE: \$\{MATCH_MAX_DISTANCE:-(\S+)\}", compose)

    assert documented is not None, ".env.example no longer sets MATCH_MAX_DISTANCE"
    assert defaulted is not None, "docker-compose.yml no longer defaults MATCH_MAX_DISTANCE"
    assert documented.group(1) == defaulted.group(1), (
        "the two shipped local-development runs disagree about the tolerance: "
        f".env.example says {documented.group(1)}, docker-compose.yml says {defaulted.group(1)}"
    )
    return float(documented.group(1))


def _compose() -> str:
    return (_SERVICE_ROOT / "docker-compose.yml").read_text(encoding="utf-8")


def _env_example() -> str:
    return (_SERVICE_ROOT / ".env.example").read_text(encoding="utf-8")


def test_the_shipped_allow_list_holds_the_bucket_the_job_contract_names() -> None:
    """The allow-list and the contract's own example are read, not remembered.

    A bucket outside ``s3_allowed_buckets`` is a permanent refusal, so the wrong
    name here is not a wrong answer to one message: the consumer publishes a
    terminal failure and deletes, every event photo is dropped on its first
    delivery, and the DLQ the alarm is built on stays empty. The name shipped
    here was ``smartdrive-photos``, which no producer sends — and it was wrong in
    the one place a developer would never look, because the deployment's own
    fixture and every integration test use the contract's name.

    The bucket is taken from ``schemas/fixtures/job_valid.json``, the contract's
    valid example, so this cannot drift from the producer's side either: whoever
    changes the bucket changes the fixture, and this fails with the name to
    change.
    """
    contract = json.loads(
        (_SERVICE_ROOT / "schemas" / "fixtures" / "job_valid.json").read_text(encoding="utf-8")
    )
    bucket = contract["bucket"]

    documented = re.search(r"^S3_ALLOWED_BUCKETS=(\[.*\])$", _env_example(), re.MULTILINE)
    in_compose = re.search(r"S3_ALLOWED_BUCKETS: '\$\{S3_ALLOWED_BUCKETS:-(\[.*\])\}'", _compose())

    assert documented is not None, ".env.example no longer sets S3_ALLOWED_BUCKETS"
    assert in_compose is not None, "docker-compose.yml no longer defaults S3_ALLOWED_BUCKETS"
    assert bucket in json.loads(documented.group(1)), (
        f".env.example's allow-list refuses {bucket!r}, the bucket the job contract names"
    )
    assert bucket in json.loads(in_compose.group(1)), (
        f"docker-compose.yml's allow-list refuses {bucket!r}, the bucket the job contract names"
    )


def test_the_shipped_dsn_names_a_service_the_same_file_defines() -> None:
    """A default that does not resolve is a deployment that never starts.

    ``make up`` runs this service's compose file and nothing else of this
    service's — so a hostname that only some other, unstarted file provides is a
    hostname that never resolves: ``/ready`` answers 503 for as long as the stack
    is up, and the worker exits 1 into its restart loop. The alternative that
    *does* resolve on the shared networks is the Go services' plain ``postgres``,
    which has no ``vector`` extension: connecting and failing every vector query
    is worse than not connecting, which is why the name is the one this file has
    to define itself.
    """
    compose = _compose()

    default = re.search(r"POSTGRES_DSN: \$\{POSTGRES_DSN:-(\S+)\}", compose)
    assert default is not None, "docker-compose.yml no longer defaults POSTGRES_DSN"

    host = PostgresDsn(default.group(1)).hosts()[0]["host"]
    rendered = re.search(rf"^  {re.escape(str(host))}:\s*$", compose, re.MULTILINE)

    assert rendered is not None, (
        f"the default DSN points at {host!r}, which this file defines no service for"
    )


def test_no_setting_a_developer_writes_into_env_is_silently_ignored() -> None:
    """Compose interpolates only the names a file mentions; ``env_file`` is the rest.

    This is the defect the anchor had: ten of the settings ``.env.example``
    documents were named there, and everything else a developer wrote into
    ``.env`` was dropped on the floor — raising ``MAX_IMAGE_SIZE_MB`` still
    refused at 20 MiB, and changing the detector or the jitter count changed
    what the recorded identity claimed without changing what the process ran.
    The invariant is the closure: every setting this service has is either named
    in the anchor or carried by an ``env_file`` entry, and there is no third
    case in which a setting is quietly ignored.

    ``required: false`` is part of the assertion on purpose — a deployment
    supplies its settings through the environment, has no ``.env``, and must not
    be stopped by a file that does not exist.
    """
    compose = _compose()
    named = set(re.findall(r"^  ([A-Z][A-Z0-9_]*):", compose, re.MULTILINE))
    unnamed = {field.upper() for field in Config.model_fields} - named

    assert unnamed, "the anchor names every setting, so this test proves nothing any more"
    assert re.search(r"(?m)^\s+env_file:\n(?:\s*- path: \.env\n\s+required: false\n)", compose), (
        "the anchor does not hand the containers a .env: "
        f"{sorted(unnamed)} can only be set from the shell"
    )


def test_the_shipped_stack_points_object_storage_at_the_same_place_as_the_queue() -> None:
    """The worker's S3 client needs an endpoint, and it is the same one SQS gets.

    ``AWS_ACCESS_KEY_ID``, ``AWS_SECRET_ACCESS_KEY`` and a region are not an
    endpoint, and a client built without one talks to real AWS S3: with
    LocalStack's ``test``/``test`` those credentials are refused by an account
    that was never ours, so the local stack indexed nothing (and, before the
    credential-refusal fix, discarded the message as well). Both settings name
    the LocalStack this stack starts, so the assertion is that they agree — not
    that a particular literal appears — and that the endpoint is on the worker
    rather than in the shared anchor, where a local default would point a
    deployment's API at LocalStack.
    """
    compose = _compose()

    sqs = re.search(r"SQS_ENDPOINT_URL: \$\{SQS_ENDPOINT_URL:-(\S+)\}", compose)
    b2 = re.search(r"B2_ENDPOINT_URL: \$\{B2_ENDPOINT_URL:-(\S+)\}", compose)

    assert sqs is not None, "docker-compose.yml no longer defaults SQS_ENDPOINT_URL"
    assert b2 is not None, (
        "the worker is built with no object-storage endpoint: its S3 fetches go to real AWS"
    )
    assert b2.group(1) == sqs.group(1), (
        f"object storage points at {b2.group(1)} while the queue points at {sqs.group(1)}; "
        "they are the same LocalStack"
    )

    anchor = compose.split("x-face-recognition:", 1)[1].split("env_file:", 1)[0]
    assert "B2_ENDPOINT_URL" not in anchor, (
        "the endpoint override sits in the shared anchor, so a deployment's API would be "
        "pointed at LocalStack by default"
    )


def test_the_shipped_tolerance_is_a_cosine_figure_for_the_metric_the_index_uses() -> None:
    """The tolerance is a distance *in* a metric, and the metric is read here, not assumed.

    The defect this pins is a unit error, and a unit error is invisible to a test
    that only knows the number: 0.6 is a defensible tolerance in the metric dlib
    measured it in and an indefensible one in this service's, and the same
    literal passes a check written for either. So the metric comes first — from
    the schema that declares the index, so that changing the index to
    ``vector_l2_ops`` fails here rather than silently re-scaling every distance —
    and the shipped figure is then held to it.

    For unit vectors ``cosine = L2² / 2``, so dlib's 0.6 is 0.18 here. The
    shipped figure must be below both that conversion and the measured impostor
    floor: the floor is what the conversion alone does not clear, and the reason
    the shipped placeholder is not a converted number. This asserts the shipped
    *placeholder*, which is what the repository hands a developer — a deployment
    sets its own tolerance from its own data, and nothing here bounds that.
    """
    models = (_SERVICE_ROOT / "database" / "models.py").read_text(encoding="utf-8")

    # The premise, from the schema rather than from this test's memory.
    assert "vector_cosine_ops" in models
    assert "vector_l2_ops" not in models

    shipped = _shipped_tolerance()

    # Not dlib's figure carried across: an L2 tolerance is a much looser cosine
    # one, and this is the assertion that fails if the number is simply the old
    # one again.
    assert shipped < _DLIB_L2_TOLERANCE
    # Not the conversion either. 0.18 is dlib's own operating point translated
    # exactly, and it is measured to admit a background crop of the photo's own
    # face (0.108-0.153), which is the failure the unit error produced.
    assert shipped < _MEASURED_IMPOSTOR_FLOOR_COSINE
    # And not so strict that it matches nobody: a non-positive tolerance is not a
    # policy, it is a service that never answers.
    assert shipped > 0


# Values for every setting that has no default in code, so a test can omit
# exactly the field it is exercising.
REQUIRED = {
    "jwks_url": "http://auth/.well-known/jwks.json",
    "match_max_distance": 0.6,
    "match_neighbours": 5,
    "s3_allowed_buckets": ["smartdrive-photos"],
    "sqs_job_queue_url": "http://sqs/jobs",
    "sqs_results_queue_url": "http://sqs/results",
}

# Env var names are the bare uppercase field names (pydantic-settings default).


def build_config(**overrides: object) -> Config:
    """Build a Config from explicit values, independent of the process environment."""
    return Config(_env_file=None, **{**REQUIRED, **overrides})


def required_without(*omitted: str) -> dict[str, object]:
    return {key: value for key, value in REQUIRED.items() if key not in omitted}


@pytest.fixture(autouse=True)
def clean_env(monkeypatch: pytest.MonkeyPatch) -> None:
    """Drop ambient settings, so each test proves what it claims.

    ``tests/conftest.py`` supplies these for the session; without this fixture an
    exported setting would satisfy a field and turn a default-value assertion
    into a statement about the developer's shell.
    """
    for field in Config.model_fields:
        monkeypatch.delenv(field.upper(), raising=False)


def test_postgres_dsn_uses_the_psycopg_driver() -> None:
    dsn = build_config().postgres_dsn

    assert dsn.scheme == "postgresql+psycopg"
    assert "asyncpg" not in str(dsn)
    assert dsn.hosts()[0]["host"] == "postgres"
    assert dsn.path == "/smartdrive"


def test_postgres_password_is_absent_from_repr() -> None:
    # The default DSN's password is also its username ("smartdrive"), so a
    # distinct password is what proves the redaction.
    cfg = build_config(postgres_dsn="postgresql+psycopg://user:s3cr3t@db:5432/smartdrive")

    assert "s3cr3t" not in repr(cfg)
    # The rest of the DSN stays readable, so repr(config) is still useful.
    assert "user:**********@db:5432/smartdrive" in repr(cfg)


@pytest.mark.parametrize("missing", ["match_max_distance", "match_neighbours", "sqs_job_queue_url"])
def test_settings_without_defaults_are_required(missing: str) -> None:
    with pytest.raises(ValidationError, match=missing):
        Config(_env_file=None, **required_without(missing))


def test_match_settings_are_read_from_the_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("MATCH_MAX_DISTANCE", "0.42")
    monkeypatch.setenv("MATCH_NEIGHBOURS", "7")

    cfg = Config(_env_file=None, **required_without("match_max_distance", "match_neighbours"))

    assert cfg.match_max_distance == 0.42
    assert cfg.match_neighbours == 7


@pytest.mark.parametrize(
    ("field", "expected"),
    [("max_image_size_mb", 20), ("max_image_pixels", 50_000_000)],
)
def test_image_limits_are_positive(field: str, expected: int) -> None:
    limit = getattr(build_config(), field)

    assert limit > 0
    assert limit == expected


def test_the_image_size_limit_is_the_same_number_in_bytes() -> None:
    """The API's upload and the worker's fetch are bounded by one setting.

    Both read image bytes and both apply a cap; the cap is expressed here once so
    the two cannot be given different numbers, which is exactly what happened
    when the storage adapter carried its own literal.
    """
    cfg = build_config(max_image_size_mb=50)

    assert cfg.max_image_size_bytes == 50 * 1024 * 1024
    assert build_config().max_image_size_bytes == 20 * 1024 * 1024


def test_secret_settings_are_secret_and_absent_from_repr() -> None:
    cfg = build_config(
        b2_access_key_id="application-key-id",
        b2_secret_access_key="application-key-value",  # noqa: S106 — a literal to look for
    )

    assert isinstance(cfg.b2_secret_access_key, SecretStr)
    assert cfg.b2_secret_access_key.get_secret_value() == "application-key-value"
    assert "application-key-value" not in repr(cfg)


def test_a_half_set_b2_credential_pair_is_refused_at_configuration() -> None:
    """One half of a credential pair is not a credential set, so it is a refusal.

    Both accidents this refuses were real, and each failed somewhere less useful
    than here: an access key with an empty secret reached aiobotocore as a
    partial pair (``PartialCredentialsError`` on every call, for ever), and a
    secret with no access key signed with an empty key id. Neither can be
    repaired by a retry, and neither is a thing a deployment meant. Falling back
    to the ``AWS_*`` chain from a half-written pair would be the guess this
    module refuses to make everywhere else — the request would be signed with
    somebody else's key and the refusal would be about them.
    """
    with pytest.raises(ValidationError, match="b2_secret_access_key"):
        build_config(b2_access_key_id="key-id")


def test_the_refusal_for_a_half_set_pair_names_the_fields_and_not_their_values() -> None:
    """The message is the one place a credential could reach a log, so it carries none.

    Every other setting is rendered by pydantic when it is refused, which is why
    ``hide_input_in_errors`` is set on this model; this refusal is written by hand,
    so the same rule has to be kept by hand.
    """
    secret = "s3cr3t-application-key"  # noqa: S105 — a literal to look for

    with pytest.raises(ValidationError) as raised:
        build_config(b2_access_key_id="key-id", b2_secret_access_key="")

    assert "b2_secret_access_key" in str(raised.value) or "b2_access_key_id" in str(raised.value)
    assert secret not in str(raised.value)
    assert "key-id" not in str(raised.value)


@pytest.mark.parametrize("empty", ["", None])
def test_an_empty_b2_credential_is_read_as_unset(empty: str | None) -> None:
    """The accident ``.env.example`` warns about is forgiven rather than fatal.

    ``B2_ACCESS_KEY_ID=`` and ``B2_SECRET_ACCESS_KEY=`` are how a hand-edited
    ``.env`` says "not configured"; the file's own warning is that the *pair* has
    to be absent rather than empty, and an empty value on both halves means the
    same thing as an absent one. It is also the documented way to say "use the
    ``AWS_*`` chain", so it must not be an error — and it must not reach the SDK
    as an empty-string credential, which is a different and worse thing than an
    absent one.
    """
    cfg = build_config(b2_access_key_id=empty, b2_secret_access_key=empty)

    assert cfg.b2_access_key_id is None
    assert cfg.b2_secret_access_key is None


def test_allowed_buckets_are_required() -> None:
    with pytest.raises(ValidationError, match="s3_allowed_buckets"):
        Config(_env_file=None, **required_without("s3_allowed_buckets"))


def test_allowed_buckets_cannot_be_empty() -> None:
    with pytest.raises(ValidationError, match="s3_allowed_buckets"):
        build_config(s3_allowed_buckets=[])


def test_config_is_frozen() -> None:
    cfg = build_config()

    with pytest.raises(ValidationError):
        cfg.worker_concurrency = 8


def test_worker_and_model_settings_have_defaults() -> None:
    cfg = build_config()

    assert cfg.worker_concurrency == 4
    assert cfg.log_level == "INFO"
    assert cfg.sqs_region == "us-east-1"
    assert cfg.sqs_max_messages == 10
    assert cfg.sqs_wait_time_seconds == 20
    assert cfg.sqs_visibility_timeout_seconds == 60
    assert cfg.face_model_name == "dlib_face_recognition_resnet_model_v1"
    assert cfg.face_model_version == "1.0"
    assert cfg.face_preprocessing_version == "1.0"
    assert cfg.face_detection_model == "hog"
    assert cfg.num_jitters == 1


def test_module_singleton_is_importable() -> None:
    from config import config

    assert isinstance(config, Config)
