"""Tests for the service configuration.

Every value a setting needs is passed explicitly, so these tests run with no
database, no queue and no object storage.
"""

from __future__ import annotations

import pytest
from pydantic import SecretStr, ValidationError

from config import Config

pytestmark = pytest.mark.unit

# Values for every setting that has no default in code, so a test can omit
# exactly the field it is exercising.
REQUIRED = {
    "b2_bucket": "smartdrive-photos",
    "jwks_issuer": "http://auth/.well-known/issuer",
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


@pytest.mark.parametrize(
    "missing", ["match_max_distance", "match_neighbours", "sqs_job_queue_url"]
)
def test_settings_without_defaults_are_required(missing: str) -> None:
    with pytest.raises(ValidationError, match=missing):
        Config(_env_file=None, **required_without(missing))


def test_match_settings_are_read_from_the_environment(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("MATCH_MAX_DISTANCE", "0.42")
    monkeypatch.setenv("MATCH_NEIGHBOURS", "7")

    cfg = Config(_env_file=None, **required_without("match_max_distance", "match_neighbours"))

    assert cfg.match_max_distance == 0.42
    assert cfg.match_neighbours == 7


def test_embedding_dim_defaults_to_128() -> None:
    assert build_config().embedding_dim == 128


@pytest.mark.parametrize(
    ("field", "expected"),
    [("max_image_size_mb", 20), ("max_image_pixels", 50_000_000)],
)
def test_image_limits_are_positive(field: str, expected: int) -> None:
    limit = getattr(build_config(), field)

    assert limit > 0
    assert limit == expected


def test_secret_settings_are_secret_and_absent_from_repr() -> None:
    cfg = build_config(b2_secret_access_key="application-key-value")  # noqa: S106

    assert isinstance(cfg.b2_secret_access_key, SecretStr)
    assert cfg.b2_secret_access_key.get_secret_value() == "application-key-value"
    assert "application-key-value" not in repr(cfg)


def test_allowed_buckets_are_required() -> None:
    with pytest.raises(ValidationError, match="s3_allowed_buckets"):
        Config(_env_file=None, **required_without("s3_allowed_buckets"))


def test_allowed_buckets_cannot_be_empty() -> None:
    with pytest.raises(ValidationError, match="s3_allowed_buckets"):
        build_config(s3_allowed_buckets=[])


def test_config_is_frozen() -> None:
    cfg = build_config()

    with pytest.raises(ValidationError):
        cfg.embedding_dim = 256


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
