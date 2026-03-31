from dataclasses import dataclass, field
import os


@dataclass(frozen=True)
class Config:
    kafka_brokers: str = field(default_factory=lambda: os.getenv("KAFKA_BROKERS", "kafka:9092"))
    kafka_group_id: str = field(default_factory=lambda: os.getenv("KAFKA_GROUP_ID", "cv-indexer"))

    topic_image_index: str = "sd.image.index"
    topic_image_indexed: str = "sd.image.indexed"
    topic_face_register: str = "sd.face.register"
    topic_index_dlq: str = "sd.image.index.dlq"

    redis_url: str = field(default_factory=lambda: os.getenv("REDIS_URL", "redis://redis:6379/0"))
    redis_embedding_ttl: int = 0
    redis_status_ttl: int = 86_400 * 7

    postgres_dsn: str = field(
        default_factory=lambda: os.getenv(
            "POSTGRES_DSN",
            "postgresql://smartdrive:smartdrive@postgres:5432/smartdrive",
        )
    )

    embedding_grpc_port: int = field(
        default_factory=lambda: int(os.getenv("EMBEDDING_GRPC_PORT", "50051"))
    )
    query_grpc_port: int = field(default_factory=lambda: int(os.getenv("QUERY_GRPC_PORT", "50052")))

    face_model: str = field(default_factory=lambda: os.getenv("FACE_MODEL", "face_recognition"))
    face_tolerance: float = field(
        default_factory=lambda: float(os.getenv("FACE_TOLERANCE", "0.45"))
    )
    embedding_dim: int = 128

    faiss_index_type: str = field(default_factory=lambda: os.getenv("FAISS_INDEX_TYPE", "flat"))
    faiss_nlist: int = 100

    worker_processes: int = field(default_factory=lambda: int(os.getenv("WORKER_PROCESSES", "0")))
    batch_size: int = field(default_factory=lambda: int(os.getenv("BATCH_SIZE", "16")))
    max_image_size_mb: int = field(
        default_factory=lambda: int(os.getenv("MAX_IMAGE_SIZE_MB", "20"))
    )

    gateway_host: str = field(default_factory=lambda: os.getenv("GATEWAY_HOST", "0.0.0.0"))
    gateway_port: int = field(default_factory=lambda: int(os.getenv("GATEWAY_PORT", "8000")))

    log_level: str = field(default_factory=lambda: os.getenv("LOG_LEVEL", "INFO"))
    otel_endpoint: str = field(default_factory=lambda: os.getenv("OTEL_ENDPOINT", ""))


# Module-level singleton
cfg = Config()
