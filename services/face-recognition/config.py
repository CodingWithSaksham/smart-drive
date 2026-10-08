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
        "postgresql://smartdrive:smartdrive@postgres:5432/smartdrive"
    )

    worker_processes: int = Field(default=1, ge=1)
    batch_size: int = Field(default=16, gt=0)

    # Images
    max_image_size_mb: int = Field(default=20, gt=0)

    # Auth
    jwks_url: AnyHttpUrl
    jwks_issuer: AnyHttpUrl  # Auth Service
    auth_enabled: bool = True  # dev-only bypass; disable at your own risk


config = Config()
