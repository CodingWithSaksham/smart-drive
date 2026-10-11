import uuid

from pgvector.sqlalchemy import Vector
from sqlalchemy import (
    BigInteger,
    Column,
    DateTime,
    ForeignKeyConstraint,
    Integer,
    String,
    UniqueConstraint,
    func,
)
from sqlalchemy.dialects.postgresql import UUID
from sqlalchemy.orm import declarative_base

from config import config

Base = declarative_base()

class EventPhoto(Base):
    __tablename__ = 'event_photos'

    event_id = Column(String, primary_key=True)
    image_id = Column(String, primary_key=True)
    image_url = Column(String, nullable=False)
    taken_at = Column(BigInteger)
    processed_at = Column(DateTime(timezone=True), server_default=func.now())

class EventFace(Base):
    __tablename__ = 'event_faces'

    id = Column(UUID(as_uuid=True), primary_key=True, default=uuid.uuid4)
    event_id = Column(String, nullable=False)
    image_id = Column(String, nullable=False)
    face_index = Column(Integer, nullable=False)
    embedding = Column(Vector(config.embedding_dim))

    __table_args__ = (
        UniqueConstraint('event_id', 'image_id', 'face_index', name='uq_event_image_face'),
        ForeignKeyConstraint(
            ['event_id', 'image_id'],
            ['event_photos.event_id', 'event_photos.image_id'],
            ondelete='CASCADE'
        )
    )

class UserProfile(Base):
    __tablename__ = 'user_profiles'

    user_id = Column(String, primary_key=True)
    embedding = Column(Vector(config.embedding_dim))
