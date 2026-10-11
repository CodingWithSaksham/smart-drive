"""The tables this service owns.

Two of them, and only two:

* :class:`UserFaceEmbedding` — one row per registered user. The primary key is
  the "one active embedding per user" rule, and ``model_name``,
  ``model_version`` and ``preprocessing_version`` record what produced the
  vector, so a change of model or of preprocessing is a deliberate re-index
  rather than vectors from two encoders being compared as if they were one.
* :class:`ProcessedJob` — one row per event job the worker has taken, so a
  redelivered message is recognised as done instead of being matched and
  published a second time.

``user_id`` is deliberately not a foreign key: users belong to auth-service,
and this service never reads that database. Nothing else is stored — the event
photos and face crops the pipeline sees are transient, and a registration is
replaced wholesale rather than accumulated.

``Base.metadata`` is what ``migrations/env.py`` hands to alembic, so these
classes describe the schema; ``migrations/versions/001_initial.py`` is what
creates it.
"""

from datetime import datetime
from enum import StrEnum
from uuid import UUID

from pgvector.sqlalchemy import VECTOR
from sqlalchemy import CheckConstraint, DateTime, Enum, Index, Text, func
from sqlalchemy.dialects.postgresql import UUID as PG_UUID
from sqlalchemy.orm import DeclarativeBase, Mapped
from sqlalchemy.orm import mapped_column as Column  # noqa

EMBEDDING_DIM = 128


class Base(DeclarativeBase):
    pass


class JobStatus(StrEnum):
    PROCESSING = "processing"
    COMPLETED = "completed"
    FAILED = "failed"


class UserFaceEmbedding(Base):
    """A user's active face embedding, replaced when they register again."""

    __tablename__ = "user_face_embeddings"

    user_id: Mapped[UUID] = Column(
        PG_UUID(as_uuid=True),
        primary_key=True,
    )
    embedding: Mapped[list[float]] = Column(
        VECTOR(EMBEDDING_DIM),
        nullable=False,
    )
    model_name: Mapped[str] = Column(Text, nullable=False)
    model_version: Mapped[str] = Column(Text, nullable=False)
    preprocessing_version: Mapped[str] = Column(Text, nullable=False)
    created_at: Mapped[datetime] = Column(
        DateTime(timezone=True),
        nullable=False,
        server_default=func.now(),
    )
    updated_at: Mapped[datetime] = Column(
        DateTime(timezone=True),
        nullable=False,
        server_default=func.now(),
    )

    __table_args__ = (
        CheckConstraint(
            f"vector_dims(embedding) = {EMBEDDING_DIM}",
            name="ck_embedding_dim",
        ),
        Index(
            "ix_user_face_embeddings_hnsw",
            "embedding",
            postgresql_using="hnsw",
            postgresql_ops={"embedding": "vector_cosine_ops"},
        ),
    )


class ProcessedJob(Base):
    """A consumed event job and what became of it, keyed for idempotency."""

    __tablename__ = "processed_jobs"

    job_key: Mapped[str] = Column(Text, primary_key=True)
    event_id: Mapped[str] = Column(Text, nullable=False)
    photo_id: Mapped[str] = Column(Text, nullable=False)
    status: Mapped[JobStatus] = Column(
        Enum(
            JobStatus,
            name="job_status",
            values_callable=lambda enum: [member.value for member in enum],
        ),
        nullable=False,
    )
    # SQS message ID of the published result — a completed or a failed one, since
    # both are published. NULL when nothing has been sent yet, and also when the
    # queue answered without an id, so NULL does not imply the row is not terminal.
    result_id: Mapped[str | None] = Column(Text, nullable=True)
    received_at: Mapped[datetime] = Column(
        DateTime(timezone=True),
        nullable=False,
        server_default=func.now(),
    )
    completed_at: Mapped[datetime | None] = Column(
        DateTime(timezone=True),
        nullable=True,
    )
