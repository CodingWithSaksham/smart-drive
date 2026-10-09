from pydantic import AnyHttpUrl, Field, PostgresDsn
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
    embedding_dim: int = Field(default=512, gt=0)

    # AWS / SQS
    aws_region: str = "us-east-1"
    aws_endpoint_url: AnyHttpUrl | None = None
    sqs_index_queue_url: AnyHttpUrl | str = ""
    sqs_dlq_url: AnyHttpUrl | str = ""

    # Images
    max_image_size_mb: int = Field(default=20, gt=0)
    s3_allowed_buckets: list[str] = Field(default_factory=lambda: ["my-bucket", "bucket"])

    # Auth
    jwks_url: AnyHttpUrl
    jwks_issuer: AnyHttpUrl  # Auth Service
    auth_enabled: bool = True  # dev-only bypass; disable at your own risk


config = Config()
