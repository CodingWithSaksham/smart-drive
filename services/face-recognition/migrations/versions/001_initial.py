"""initial

Revision ID: 001
Revises: 
Create Date: 2026-10-09 19:16:00.000000

"""
from alembic import op
import sqlalchemy as sa
from sqlalchemy.dialects import postgresql
import pgvector.sqlalchemy

# Model dimension is pending final team decision (InsightFace 512d vs dlib 128d)
# Hardcoded to 512 as a placeholder. Must be finalized before production.
PENDING_EMBEDDING_DIM = 512

# revision identifiers, used by Alembic.
revision = '001'
down_revision = None
branch_labels = None
depends_on = None

def upgrade() -> None:
    # Ensure vector extension exists
    op.execute('CREATE EXTENSION IF NOT EXISTS vector;')

    op.create_table('event_photos',
        sa.Column('event_id', sa.String(), nullable=False),
        sa.Column('image_id', sa.String(), nullable=False),
        sa.Column('image_url', sa.String(), nullable=False),
        sa.Column('taken_at', sa.BigInteger(), nullable=True),
        sa.Column('processed_at', sa.DateTime(timezone=True), server_default=sa.text('now()'), nullable=True),
        sa.PrimaryKeyConstraint('event_id', 'image_id')
    )
    
    op.create_table('user_profiles',
        sa.Column('user_id', sa.String(), nullable=False),
        sa.Column('embedding', pgvector.sqlalchemy.Vector(PENDING_EMBEDDING_DIM), nullable=True),
        sa.PrimaryKeyConstraint('user_id')
    )

    op.create_table('event_faces',
        sa.Column('id', postgresql.UUID(as_uuid=True), nullable=False),
        sa.Column('event_id', sa.String(), nullable=False),
        sa.Column('image_id', sa.String(), nullable=False),
        sa.Column('face_index', sa.Integer(), nullable=False),
        sa.Column('embedding', pgvector.sqlalchemy.Vector(PENDING_EMBEDDING_DIM), nullable=True),
        sa.ForeignKeyConstraint(['event_id', 'image_id'], ['event_photos.event_id', 'event_photos.image_id'], ondelete='CASCADE'),
        sa.PrimaryKeyConstraint('id'),
        sa.UniqueConstraint('event_id', 'image_id', 'face_index', name='uq_event_image_face')
    )

    # Create HNSW index
    op.execute(
        "CREATE INDEX idx_event_faces_embedding ON event_faces USING hnsw (embedding vector_cosine_ops) WITH (m = 16, ef_construction = 64);"
    )


def downgrade() -> None:
    op.drop_index('idx_event_faces_embedding', table_name='event_faces')
    op.drop_table('event_faces')
    op.drop_table('user_profiles')
    op.drop_table('event_photos')
    op.execute('DROP EXTENSION IF EXISTS vector;')
