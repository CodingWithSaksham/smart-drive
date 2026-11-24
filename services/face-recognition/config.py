"""Runtime configuration.

``config`` is the process-wide singleton every module imports. Settings are
read from the environment under their bare uppercase names — ``POSTGRES_DSN``,
``MATCH_MAX_DISTANCE``, ``B2_SECRET_ACCESS_KEY`` — with ``.env`` filling in
local development; ``.env.example`` lists the whole set.

A setting has no default when no value would be correct for every deployment:
a missing one must fail at startup instead of falling back to a guess.
"""

import logging
from collections.abc import Iterable
from typing import Any, Literal

from pydantic import (
    AnyHttpUrl,
    Field,
    PostgresDsn,
    SecretStr,
    field_validator,
    model_validator,
)
from pydantic_settings import BaseSettings, SettingsConfigDict

# One megabyte, for the settings that are expressed in them and applied as byte
# counts. Named rather than multiplied out at each use, so the two readers of an
# image's bytes cannot disagree about how big a megabyte is.
_BYTES_PER_MB = 1024 * 1024


def _redacted_dsn(dsn: PostgresDsn) -> str:
    """``postgresql+psycopg://user:**********@host:5432/db`` — safe to log."""
    host = dsn.hosts()[0]
    credentials = f"{host['username']}:**********@" if host.get("username") is not None else ""
    port = f":{host['port']}" if host.get("port") else ""
    return f"{dsn.scheme}://{credentials}{host['host']}{port}{dsn.path}"


class Config(BaseSettings):
    model_config = SettingsConfigDict(
        env_file=".env",
        env_file_encoding="utf-8",
        extra="ignore",
        # A configuration failure is raised while this module is imported, before
        # either entrypoint has installed a log format, so what pydantic renders
        # is what a deployment reads. Its default rendering quotes the offending
        # input — which for `postgres_dsn` is a connection string, and truncating
        # the middle of one leaves the password at the end. The refusal still
        # names the field, which is the part an operator acts on.
        hide_input_in_errors=True,
        # `config` is a read-only singleton — nothing in the service assigns to
        # it — so keep that an enforced invariant instead of a convention.
        frozen=True,
    )

    # PostgreSQL. psycopg 3 backs both the async engine the worker uses and the
    # connection Alembic migrations run on.
    postgres_dsn: PostgresDsn = PostgresDsn(
        "postgresql+psycopg://smartdrive:smartdrive@postgres:5432/smartdrive"
    )

    # Worker
    worker_concurrency: int = Field(default=4, ge=1)
    # The longest one job may run before this worker gives up on it and lets the
    # queue decide. Without it a job that never returns holds the batch's
    # ``gather`` open for ever: ``poll_once`` never returns, the loop never polls
    # again, and the process keeps answering its metrics port with an "up" alert
    # that stays green while it consumes nothing. There is no zero: "no bound" is
    # the state this setting exists to remove. Twice the default visibility
    # timeout, so the bound is the backstop for a job that never returns rather
    # than a limit shorter than the window SQS is already measuring — a
    # deployment that lengthens one should lengthen the other.
    job_timeout_seconds: int = Field(default=120, ge=1)
    # The level this process's own records are written at, named rather than free
    # text because `logging` accepts the names it defines and nothing else: a
    # deployment that spelled one wrong used to reach the logging call and die
    # there — outside the worker's own boundary, and at import for the API — so
    # the refusal belongs here, with every other setting this service cannot run
    # with. The spelling is normalised, so `info` and `INFO` are one value.
    log_level: str = "INFO"
    # The port the worker serves its metrics on. The service runs two processes
    # from one image, and the numbers that say what the worker is doing — the
    # queue's lag, the dead-letter events — live in the worker and nowhere else,
    # so the worker is a scrape target of its own rather than something the API
    # could report on behalf of. The API's port is its HTTP one and is not this.
    # A default is safe here because the port is inside one container, unlike the
    # API's published port; a deployment that runs several workers in one network
    # namespace overrides it.
    worker_metrics_port: int = Field(default=9100, ge=1, le=65535)

    # SQS
    # The queue the worker consumes event-photo jobs from, and the queue it
    # publishes matching results to. Both are required: a worker without a
    # queue is a misconfiguration, not a default.
    sqs_job_queue_url: AnyHttpUrl
    sqs_results_queue_url: AnyHttpUrl
    sqs_region: str = "us-east-1"
    # Unset against real AWS; LocalStack needs the endpoint override.
    sqs_endpoint_url: AnyHttpUrl | None = None
    sqs_max_messages: int = Field(default=10, ge=1, le=10)
    sqs_wait_time_seconds: int = Field(default=20, ge=0, le=20)
    sqs_visibility_timeout_seconds: int = Field(default=60, ge=0)

    # Face matching. Required: the deployment owns the tolerance, and a default
    # here would silently change who matches whom.
    #
    # **What the number is a distance in, because the number alone does not say
    # it.** This service compares with *cosine* distance over unit-normalised
    # 128-d vectors: the matcher asks PostgreSQL for ``cosine_distance`` and the
    # index is built with ``vector_cosine_ops`` (``database/repositories.py``,
    # ``database/models.py``). The tolerance the service inherited, 0.6, is
    # dlib's own figure and it is an *L2* distance — dlib normalises nothing and
    # the index this service used to write was ``vector_l2_ops``. The two
    # metrics are not interchangeable, and for unit vectors they are related
    # exactly by ``cosine = L2² / 2`` (from ``||a - b||² = 2 - 2·a·b``), so dlib's
    # 0.6 is **0.18** here. Whoever moves the metric moves this number with it:
    # a tolerance copied across the two unchanged is a different policy, not the
    # same one — 0.6 as a cosine distance admits the crop of a photo that holds
    # no face at all (measured at 0.11-0.15 on ``tests/data/sample_face.jpg``,
    # against 0.75-1.0 for genuinely unrelated vectors), which is why the
    # failure it caused was silent rather than loud.
    #
    # The value a local run starts from is a placeholder in ``.env.example`` and
    # ``docker-compose.yml``, and it is deliberately not a calibrated one: no
    # evaluation data ships with this repository, so no number here is evidence
    # about a population. A deployment sets its own, from its own data, against
    # its own false-accept/false-reject trade-off.
    match_max_distance: float = Field(ge=0, le=2)  # cosine distance, so 0..2
    match_neighbours: int = Field(ge=1)

    # The tolerance the retroactive scan runs at, and it is deliberately not
    # `match_max_distance`. The two compare in opposite directions: the forward
    # one asks whether a face resembles one of the registered users, while this
    # one asks whether a registration resembles one of the faces the service has
    # ever stored — so the number of comparisons, and with it the expected number
    # of false accepts, scales with the size of the whole table rather than with
    # the size of one gallery. Nothing has calibrated that trade-off in this
    # repository, and the forward figure is not evidence about it: it is a
    # measurement over one photograph (`tests/unit/test_config.py`), and the
    # deployment's reverse direction needs its own data. Required with no default
    # for the same reason as the forward one — a default here would silently
    # decide who matches whom (`docs/retroactive-matching.md` §4).
    retroactive_max_distance: float = Field(ge=0, le=2)  # cosine distance, so 0..2
    # How far the scan's window may grow before it stops and says so. The bound
    # exists because a scan that grew without end would hold a registration for
    # ever, and it is a number of candidates rather than a time so that one
    # user's answer cannot differ from another's because of machine load. A
    # deployment whose catalogue is larger than this should raise it: reaching it
    # means the scan returned an answer it could not prove complete, which it
    # warns about, and the warning is what an operator acts on.
    retroactive_max_probes: int = Field(default=1_000_000, ge=1)

    # Identity of the embeddings in the index, so a model or preprocessing
    # change can be re-indexed deliberately rather than mixed in.
    face_model_name: str = "dlib_face_recognition_resnet_model_v1"
    face_model_version: str = "1.0"
    # The operator's own expression of a preprocessing change. What a row records
    # is `recorded_preprocessing_version` below, which composes this base with the
    # two settings that move the encoding on their own.
    # 1.1: photos are shrunk to a 2048 px longest side before detection
    # (indexer/inference.py, _MAX_DETECTION_SIDE).
    face_preprocessing_version: str = "1.1"
    face_detection_model: Literal["hog", "cnn"] = "hog"
    num_jitters: int = Field(default=1, ge=1)

    # Object storage (S3-compatible; production is Backblaze B2):
    #   B2_ENDPOINT_URL=https://s3.<bucket-region>.backblazeb2.com
    #   B2_REGION=<bucket-region>  (e.g. us-west-004, not us-east-1)
    # Anything left unset falls back to aiobotocore's standard AWS_* env vars
    # and credential chain (which is how tests reach LocalStack).
    b2_endpoint_url: AnyHttpUrl | None = None
    b2_region: str = "us-east-1"
    b2_access_key_id: str | None = None
    b2_secret_access_key: SecretStr | None = None
    # Buckets the service may read image references from; a reference arrives as
    # an s3:// URI, so the allowlist is what keeps it inside our own storage.
    # There is deliberately no single "the bucket" setting beside it: the bucket
    # a fetch goes to is the one the message names, and this list is what decides
    # whether that name is one of ours. A second setting could only disagree
    # with this one, and nothing reads it. (The same ruling removed
    # ``jwks_issuer``, which auth never sets, and ``embedding_dim``, which the
    # schema owns.)
    s3_allowed_buckets: list[str] = Field(min_length=1)

    # Images
    max_image_size_mb: int = Field(default=20, gt=0)
    # Cap on decoded pixels, so a small compressed file cannot expand into an
    # unbounded bitmap.
    max_image_pixels: int = Field(default=50_000_000, gt=0)

    # Auth.
    #
    # The audience is the one claim the two services have to agree on. auth-service
    # mints `aud` from its own `JWT_AUDIENCE` into every token it signs — that
    # environment variable and the default below are two halves of a single value —
    # and a token naming any other audience is refused, as is one naming none at
    # all: an audience is passed to the verifier, which is what makes the claim
    # required rather than merely read. A deployment that overrides `JWT_AUDIENCE`
    # on auth-service sets this to the same value. **Access tokens signed before
    # both halves deploy are rejected**, and the last of them is gone once
    # auth-service's `ACCESS_TOKEN_EXPIRY` (15 minutes by default) has elapsed
    # since the deploy. That bound is the whole transition here because this
    # service verifies access tokens only: a refresh token is refused outright
    # whatever it carries (`auth/jwks.py`), so its far longer lifetime bounds
    # nothing on this side.
    #
    # The empty string is refused, because the two services read a set-but-empty
    # `JWT_AUDIENCE` in opposite directions and the difference is every request
    # this service answers. auth-service's `getEnv` treats it as unset and keeps
    # stamping its default — its `.env.example` documents `JWT_AUDIENCE=` as
    # safe — while `pydantic-settings` reads the variable as the empty string
    # (`env_ignore_empty` defaults to false). An audience of `""` matches no
    # token, so the deployment would answer 401 to every authenticated request
    # with nothing failing at boot. Refused here instead, where it is read.
    jwt_audience: str = Field(default="smartdrive", min_length=1)
    # There is no issuer setting: auth-service stamps an `iss`, and nothing here
    # pins an issuer to check it against.
    jwks_url: AnyHttpUrl
    auth_enabled: bool = True  # dev-only bypass; disable at your own risk

    @model_validator(mode="after")
    def _the_b2_credential_pair_or_none_of_it(self) -> "Config":
        """An empty credential setting read as unset, and a half-set pair refused.

        The pair is passed to aiobotocore together or not at all, and neither
        half alone is a credential set: ``aws_access_key_id=""`` with no secret
        is what the SDK raises ``PartialCredentialsError`` for, and an empty
        secret signs every request with nothing and comes back ``403`` — which
        the service cannot tell from a revoked key. So the two accidents are
        handled differently, on purpose:

        * **both empty or absent** — the pair is unset, and the client falls
          back to the standard ``AWS_*`` chain and task role exactly as if the
          settings were not there. This is the accident ``.env.example`` warns
          about (`leave both unset — not present, rather than empty`), and it is
          also the documented way to say "use the chain", so it is not an error.
          Empty is read as unset for both halves, and an empty ``SecretStr`` is
          falsy as a plain string is, which is what makes the two tests below
          truthiness rather than ``is None``.
        * **exactly one set** — a refusal, here, at configuration. Falling back
          to another credential set from a half-written pair is the guess this
          module refuses to make everywhere else, and it is a guess with a
          specific cost: the request is signed with somebody else's key, and the
          refusal that comes back is about *them*.

        The refusal names the fields and not the values, which is this module's
        rule for every setting: ``hide_input_in_errors`` covers the rendering
        pydantic does, and a credential is the one value that must not reach a
        log through a message this service wrote.
        """
        key, secret = bool(self.b2_access_key_id), bool(self.b2_secret_access_key)
        if key != secret:
            raise ValueError(
                "b2_access_key_id and b2_secret_access_key must both be set, or both be "
                "left unset to use the standard AWS_* environment variables and credential "
                "chain: exactly one of the pair is empty or unset here"
            )
        if not key:
            object.__setattr__(self, "b2_access_key_id", None)
            object.__setattr__(self, "b2_secret_access_key", None)
        return self

    @field_validator("log_level")
    @classmethod
    def _a_level_this_process_can_apply(cls, value: str) -> str:
        """The level's name, in the spelling ``logging`` uses, or a refusal.

        ``logging.getLevelNamesMapping()`` is the module's own answer to what it
        will accept, asked rather than restated — a hard-coded list here would be
        a second copy of it, and would go stale the day logging grew a name.
        """
        level = value.upper()
        if level not in logging.getLevelNamesMapping():
            raise ValueError(f"unknown logging level {value!r}")
        return level

    @property
    def recorded_preprocessing_version(self) -> str:
        """The preprocessing version recorded with every vector and queried with every face.

        ``face_detection_model`` and ``num_jitters`` move the encoding as surely
        as a different model does — the detector decides which pixels are cropped,
        the jitter count decides how the encoder averages its answer — and neither
        was part of what a row recorded. A deployment could change either one,
        keep the recorded version, and have vectors from two pipelines compared as
        though one had produced them: every distance still lands in ``[0, 2]``,
        and nothing fails.

        So the version that is recorded is derived, here and nowhere else, from
        the configured base plus those two settings. Both record sites —
        ``api/signup.py`` when it registers, ``indexer/matching.py`` when it
        queries — read this one property, so a second place that formatted its
        own string would be the same defect in a new shape.

        The base remains the operator's. The decode, the colour order and the
        encoding's alignment model move the vector too and have no setting behind
        them, so a change there is still expressed by hand: the composed value
        keeps that expression in front of the two knobs rather than replacing it.

        Deriving this changed the value from ``"1.0"`` to ``"1.0+det=hog+jit=1"``,
        which is an identity change in its own right: every row written before it
        is from another identity and has to be re-registered. See
        ``docs/model-upgrade.md``.
        """
        return (
            f"{self.face_preprocessing_version}+det={self.face_detection_model}"
            f"+jit={self.num_jitters}"
        )

    @property
    def identity(self) -> dict[str, str]:
        """The three values a stored vector is signed with, as the one value they are.

        A vector means nothing on its own: it is comparable only with vectors
        produced by the same model, version and preprocessing, and every writer
        and reader of the index passes exactly those three — as the keyword
        arguments ``database/repositories.py`` takes them by. So they are one
        value rather than three settings that must be spelled out in agreement,
        and a call site is ``**settings.identity``.

        That is not tidiness. Six sites used to compose the triple by hand, and a
        fourth component added to one of them is invisible to the others: the
        vectors of two pipelines are then compared as though one had produced
        both, every distance still lands in ``[0, 2]``, and nothing fails. One
        definition is what makes that a change rather than a drift.

        The preprocessing version is the derived
        :attr:`recorded_preprocessing_version` and never the raw
        ``face_preprocessing_version``: the composed string is what a row
        records, and the base is only an input to it.
        """
        return {
            "model_name": self.face_model_name,
            "model_version": self.face_model_version,
            "preprocessing_version": self.recorded_preprocessing_version,
        }

    @property
    def max_image_size_bytes(self) -> int:
        """``max_image_size_mb`` as a byte count — the one number the byte caps use.

        Two processes read image bytes and each has a seam for the cap: the
        signup upload stops reading one byte past the limit, and the storage
        adapter refuses an object whose declared size is past its own. Both have
        to be told the *same* number, and they were not: the upload read this
        setting while the adapter carried a literal no entrypoint ever
        overrode, so an operator who raised the setting to 50 MB got the API
        accepting a 30 MB photo that the worker refused — permanently, since an
        object past the cap is a terminal failure and the message is deleted.

        The conversion lives here, in the setting's own words, so a second place
        that multiplied by 1024 twice is a place that can disagree with this one.
        """
        return self.max_image_size_mb * _BYTES_PER_MB

    def __repr_args__(self) -> Iterable[tuple[str | None, Any]]:
        """Redact the DSN's password, so ``repr(config)`` is safe to log."""
        for name, value in super().__repr_args__():
            yield name, _redacted_dsn(value) if name == "postgres_dsn" else value


config = Config()
