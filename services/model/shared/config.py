from pydantic import Field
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

    # Kafka
    kafka_brokers: str = "kafka:9092"
    kafka_group_id: str = "cv-indexer"

    topic_image_index: str = "sd.image.index"
    topic_image_indexed: str = "sd.image.indexed"
    topic_face_register: str = "sd.face.register"
    topic_index_dlq: str = "sd.image.index.dlq"

    # Redis
    redis_url: str = "redis://redis:6379/0"
    redis_embedding_ttl: int = Field(default=0, ge=0)
    redis_status_ttl: int = Field(default=86_400 * 7, ge=0)

    # PostgreSQL
    postgres_dsn: str = "postgresql://smartdrive:smartdrive@postgres:5432/smartdrive"

    # gRPC
    embedding_grpc_port: int = Field(default=50051, ge=1, le=65535)
    query_grpc_port: int = Field(default=50052, ge=1, le=65535)

    # Face recognition
    face_model: str = "face_recognition"
    face_tolerance: float = Field(default=0.45, ge=0.0, le=1.0)
    embedding_dim: int = Field(default=128, gt=0)

    # FAISS
    faiss_index_type: str = "flat"
    faiss_nlist: int = Field(default=100, gt=0)

    # Workers
    worker_processes: int = Field(default=0, ge=0)
    batch_size: int = Field(default=16, gt=0)

    # Images
    max_image_size_mb: int = Field(default=20, gt=0)

    # Gateway
    gateway_host: str = "0.0.0.0"
    gateway_port: int = Field(default=8000, ge=1, le=65535)

    # Observability
    log_level: str = "INFO"
    otel_endpoint: str = ""

    # Auth (JWT validation via auth-service JWKS)
    jwks_url: str = ""  # REQUIRED in deployed gateway: set JWKS_URL env
    # (e.g. https://auth.domain.com/.well-known/jwks.json)
    jwks_cache_ttl: int = Field(default=300, ge=0)  # 0 = always refetch (tests)
    auth_enabled: bool = True  # dev-only bypass; disable at your own risk


cfg = Config()
