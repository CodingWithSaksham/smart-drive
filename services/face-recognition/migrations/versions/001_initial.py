"""user face embeddings and processed jobs

Revision ID: 001
Revises:
Create Date: 2026-10-09 19:16:00.000000

The whole schema. It replaces the revision this service was first sketched
around, whose tables (``event_photos``, ``event_faces``, ``user_profiles``)
persisted event-face embeddings for a query-later index. The pipeline that
shipped instead is transient: a face is matched against the registered users on
the way through and only the result is published, so no event photo, crop or
embedding is stored — and the service has never been deployed, so there is no
database holding the old schema to migrate away from.
"""

import sqlalchemy as sa
from alembic import op
from pgvector.sqlalchemy import Vector
from sqlalchemy.dialects import postgresql

# dlib's encoder returns 128-dimensional vectors. A different size is a new
# revision, not an edit to this one.
EMBEDDING_DIM = 128

# revision identifiers, used by Alembic.
revision = "001"
down_revision = None
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.execute("CREATE EXTENSION IF NOT EXISTS vector;")

    op.create_table(
        "user_face_embeddings",
        sa.Column("user_id", postgresql.UUID(as_uuid=True), nullable=False),
        sa.Column("embedding", Vector(EMBEDDING_DIM), nullable=False),
        # What produced `embedding`: vectors are only comparable within one
        # (model, version, preprocessing) triple, and this is what says which.
        sa.Column("model_name", sa.Text(), nullable=False),
        sa.Column("model_version", sa.Text(), nullable=False),
        sa.Column("preprocessing_version", sa.Text(), nullable=False),
        sa.Column(
            "created_at",
            sa.DateTime(timezone=True),
            server_default=sa.text("now()"),
            nullable=False,
        ),
        sa.Column(
            "updated_at",
            sa.DateTime(timezone=True),
            server_default=sa.text("now()"),
            nullable=False,
        ),
        # `user_id` is the primary key, so a user has one active embedding and
        # registration replaces it. Deliberately not a foreign key: users are
        # auth-service's, and this service never reads that database.
        sa.PrimaryKeyConstraint("user_id"),
        sa.CheckConstraint(f"vector_dims(embedding) = {EMBEDDING_DIM}", name="ck_embedding_dim"),
    )
    # Cosine, matching the distance the matcher searches with. HNSW over any
    # other operator class would rank the same faces differently.
    op.create_index(
        "ix_user_face_embeddings_hnsw",
        "user_face_embeddings",
        ["embedding"],
        postgresql_using="hnsw",
        postgresql_ops={"embedding": "vector_cosine_ops"},
    )

    # Durable job state: one row per consumed message, so a redelivery is seen
    # as done rather than matched and published twice.
    op.create_table(
        "processed_jobs",
        # The 512 is `JOB_KEY_MAX_CHARS` from the model, written out rather than
        # imported for the same reason the status values are: this revision is a
        # frozen snapshot, and a revision that reads live application code changes
        # meaning the next time that code does. It is a bound the schema has to
        # carry — the key is a btree entry — so `TEXT`, which enforces no length
        # at all, is not what the model means by it.
        sa.Column("job_key", sa.String(512), nullable=False),
        sa.Column("event_id", sa.Text(), nullable=False),
        sa.Column("photo_id", sa.Text(), nullable=False),
        # The values are literals, not `JobStatus` imported from the models:
        # this revision is a frozen snapshot of the schema, and a revision that
        # reads live application code changes meaning the next time the model
        # does. Lowercase because the model's `values_callable` stores the
        # members' values rather than their names.
        sa.Column(
            "status",
            sa.Enum("processing", "completed", "failed", name="job_status"),
            nullable=False,
        ),
        # SQS message id of the published result; NULL until the match completes.
        sa.Column("result_id", sa.Text(), nullable=True),
        sa.Column(
            "received_at",
            sa.DateTime(timezone=True),
            server_default=sa.text("now()"),
            nullable=False,
        ),
        sa.Column("completed_at", sa.DateTime(timezone=True), nullable=True),
        sa.PrimaryKeyConstraint("job_key"),
    )


def downgrade() -> None:
    op.drop_index("ix_user_face_embeddings_hnsw", table_name="user_face_embeddings")
    op.drop_table("user_face_embeddings")
    op.drop_table("processed_jobs")
    # `drop_table` does not drop the type that column created, and one left
    # behind makes the next `upgrade` fail on "type job_status already exists".
    op.execute("DROP TYPE IF EXISTS job_status")
    op.execute("DROP EXTENSION IF EXISTS vector;")
