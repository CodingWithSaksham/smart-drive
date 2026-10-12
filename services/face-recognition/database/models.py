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
from sqlalchemy import CheckConstraint, DateTime, Enum, Index, String, Text, func
from sqlalchemy.dialects.postgresql import UUID as PG_UUID
from sqlalchemy.orm import DeclarativeBase, Mapped
from sqlalchemy.orm import mapped_column as Column  # noqa

EMBEDDING_DIM = 128

# The most characters ``ProcessedJob.job_key`` may hold — the bound the schema
# states and the consumer refuses a longer key by, before the claim.
#
# The key is a primary key, so PostgreSQL has to fit it in a btree entry and
# refuses one past 2704 bytes. Measured against the deployment's own PostgreSQL
# 16, an incompressible 2736-byte key fails with "index row size 2752 exceeds
# btree version 4 maximum 2704" — long before any 256 KiB message cap. A
# ``String(n)`` length counts *characters*, and one character is up to four bytes
# in UTF-8, so 512 characters is at most 2048 bytes: under the index's limit with
# 656 bytes to spare, the index tuple's own overhead included.
#
# It is far above anything this service is sent, too. The contract's own key
# convention — ``evt:<event_id>/photo:<photo_id>`` — is 83 characters for two
# UUIDs, and a log record already repeats 128 characters of a key
# (``observability.MAX_CORRELATION_IN_LOG``). The bound is not there to shorten
# keys; it is there to state the limit the index enforces, so a producer's
# over-long key is refused as the contract failure it is rather than discovered
# by the database.
JOB_KEY_MAX_CHARS = 512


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

    # Bounded rather than ``Text``: the primary key is a btree entry, and this is
    # the number the index can hold (see ``JOB_KEY_MAX_CHARS``). A ``Text`` key
    # left the limit to be discovered by PostgreSQL inside ``claim_job``, where it
    # surfaced as a database error rather than as the producer's mistake.
    job_key: Mapped[str] = Column(String(JOB_KEY_MAX_CHARS), primary_key=True)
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
