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

from pgvector.sqlalchemy import Vector
from sqlalchemy import CheckConstraint, Column, DateTime, Index, Text, func
from sqlalchemy.dialects.postgresql import UUID
from sqlalchemy.orm import declarative_base

Base = declarative_base()

# dlib's encoder returns 128-dimensional vectors, and revision 001 fixes the
# column at that size. This constant is the shape of the stored schema, so it is
# frozen here rather than configured: no setting may describe the column
# differently from the migration that built it.
EMBEDDING_DIM = 128


class UserFaceEmbedding(Base):
    """A user's active face embedding, replaced when they register again."""

    __tablename__ = "user_face_embeddings"

    user_id = Column(UUID(as_uuid=True), primary_key=True)
    embedding = Column(Vector(EMBEDDING_DIM), nullable=False)
    model_name = Column(Text, nullable=False)
    model_version = Column(Text, nullable=False)
    preprocessing_version = Column(Text, nullable=False)
    created_at = Column(DateTime(timezone=True), nullable=False, server_default=func.now())
    updated_at = Column(DateTime(timezone=True), nullable=False, server_default=func.now())

    __table_args__ = (
        CheckConstraint(f"vector_dims(embedding) = {EMBEDDING_DIM}", name="ck_embedding_dim"),
        # Cosine distance, one index: it is the metric the matcher queries with.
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

    job_key = Column(Text, primary_key=True)
    event_id = Column(Text, nullable=False)
    photo_id = Column(Text, nullable=False)
    status = Column(Text, nullable=False)  # processing | completed | failed
    # SQS message id of the published result; NULL until the match completes.
    result_id = Column(Text, nullable=True)
    received_at = Column(DateTime(timezone=True), nullable=False, server_default=func.now())
    completed_at = Column(DateTime(timezone=True), nullable=True)
