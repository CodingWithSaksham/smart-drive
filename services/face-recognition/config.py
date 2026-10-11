from pydantic import AnyHttpUrl, Field, PostgresDsn, SecretStr
from pydantic_settings import BaseSettings, SettingsConfigDict


class Config(BaseSettings):
    model_config = SettingsConfigDict(
        env_file=".env",
        env_file_encoding="utf-8",
        extra="ignore",
        # `cfg` is a read-only singleton — nothing in the service assigns to it
        # — so keep that an enforced invariant instead of a convention.
        frozen=True,
    )

    # PostgreSQL
    postgres_dsn: PostgresDsn = PostgresDsn(
        "postgresql+asyncpg://smartdrive:smartdrive@postgres:5432/smartdrive"
    )

    worker_processes: int = Field(default=1, ge=1)
    batch_size: int = Field(default=16, gt=0)
    embedding_dim: int = Field(default=128, gt=0)

    # AWS / SQS
    aws_region: str = "us-east-1"
    aws_endpoint_url: AnyHttpUrl | None = None
    sqs_index_queue_url: AnyHttpUrl
    sqs_dlq_url: AnyHttpUrl

    # Object storage (S3-compatible). Production uses Backblaze B2:
    #   S3_ENDPOINT_URL=https://s3.<bucket-region>.backblazeb2.com
    #   S3_REGION=<bucket-region>  (e.g. us-west-004, not us-east-1)
    #   S3_ACCESS_KEY_ID=<application keyID>
    #   S3_SECRET_ACCESS_KEY=<application key>
    # Anything left unset falls back to aiobotocore's standard AWS_* env vars
    # and credential chain (which is how tests reach LocalStack).
    s3_endpoint_url: AnyHttpUrl | None = None
    s3_region: str = "us-east-1"
    s3_access_key_id: str | None = None
    s3_secret_access_key: SecretStr | None = None

    # Images
    max_image_size_mb: int = Field(default=20, gt=0)
    s3_allowed_buckets: list[str]

    # Auth
    jwks_url: AnyHttpUrl
    jwks_issuer: AnyHttpUrl  # Auth Service
    auth_enabled: bool = True  # dev-only bypass; disable at your own risk


config = Config()
