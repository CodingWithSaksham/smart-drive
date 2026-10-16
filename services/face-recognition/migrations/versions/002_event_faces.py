"""an embedding per detected event face, for a registration that comes later

Revision ID: 002
Revises: 001
Create Date: 2026-10-16 13:05:00.000000

The table a user who registers *after* an event is matched against. The worker
detects a photograph's faces, matches them against the users who exist at that
moment and then lets the photograph go, so a late registration was not in the
gallery that was searched and nothing about the faces it did not match survives
the job. One 128-dimensional vector per detected face is what turns their
arrival into a query rather than a second pass over every photograph.

**This is not the ``event_faces`` named in ``001``'s docstring.** That name
belonged to the abandoned first sketch, whose ``event_faces`` held a face index
against a persisted ``event_photos`` row. This is the table the shipped design
keeps, and ``001`` — a frozen revision — is deliberately not edited to say so.

``001`` is frozen for the two claims of its own that this revision supersedes,
as well: it calls itself "The whole schema", which stops being true here, and it
says that "no event photo, crop or embedding is stored" — still true of the
photo and the crop, and false of the embedding, one of which per detected face
now outlives the job that produced it. Read that docstring as what the schema
was at ``001``, not as what ``upgrade head`` leaves.

Nothing here reads the application: the dimension, the constraint name and
every index name are written out, so this revision means what it meant when it
ran rather than what the models mean the next time they change.
"""

import sqlalchemy as sa
from alembic import op
from pgvector.sqlalchemy import Vector
from sqlalchemy.dialects import postgresql

# dlib's encoder returns 128-dimensional vectors, the length `001` stores user
# embeddings at. Written out rather than imported from `database.models`, for
# the reason above.
EMBEDDING_DIM = 128

# revision identifiers, used by Alembic.
revision = "002"
down_revision = "001"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.create_table(
        "event_faces",
        # A surrogate key, and the row's only identity: nothing about a detected
        # face distinguishes it, which is why a redelivered job replaces a
        # photograph's rows wholesale instead of matching them up.
        sa.Column("id", postgresql.UUID(as_uuid=True), nullable=False),
        # `Text`, not `uuid`, mirroring `processed_jobs`: the wire contract
        # carries both ids as plain strings, and this service never reads the
        # database that owns them.
        sa.Column("event_id", sa.Text(), nullable=False),
        sa.Column("photo_id", sa.Text(), nullable=False),
        sa.Column("embedding", Vector(EMBEDDING_DIM), nullable=False),
        # What produced `embedding`, as on `user_face_embeddings`: vectors are
        # only comparable within one (model, version, preprocessing) triple.
        # Here the triple is also the filter the scan runs under.
        sa.Column("model_name", sa.Text(), nullable=False),
        sa.Column("model_version", sa.Text(), nullable=False),
        sa.Column("preprocessing_version", sa.Text(), nullable=False),
        sa.Column(
            "created_at",
            sa.DateTime(timezone=True),
            server_default=sa.text("now()"),
            nullable=False,
        ),
        sa.PrimaryKeyConstraint("id"),
        sa.CheckConstraint(
            f"vector_dims(embedding) = {EMBEDDING_DIM}",
            name="ck_event_faces_embedding_dim",
        ),
    )
    # Cosine, matching the distance the scan ranks by, and — unlike the
    # embeddings index — that is load-bearing a second way: the scan is written
    # as `ORDER BY embedding <=> :query LIMIT k`, which is index-eligible only
    # over this operator class. Any other one leaves the query correct and
    # sequential.
    op.create_index(
        "ix_event_faces_hnsw",
        "event_faces",
        ["embedding"],
        postgresql_using="hnsw",
        postgresql_ops={"embedding": "vector_cosine_ops"},
    )
    # Neither of these is the scan's: the scan orders by distance and looks
    # nothing up by id. `photo_id` is how the replacement path finds a
    # photograph's rows and `event_id` how a deletion finds an event's.
    op.create_index("ix_event_faces_photo_id", "event_faces", ["photo_id"])
    op.create_index("ix_event_faces_event_id", "event_faces", ["event_id"])


def downgrade() -> None:
    # Each index dropped before the table that carries it, as `001` drops its
    # own: `drop_table` would take them with it, and a downgrade that reads like
    # the upgrade is one that can be checked against it.
    op.drop_index("ix_event_faces_hnsw", table_name="event_faces")
    op.drop_index("ix_event_faces_photo_id", table_name="event_faces")
    op.drop_index("ix_event_faces_event_id", table_name="event_faces")
    op.drop_table("event_faces")
