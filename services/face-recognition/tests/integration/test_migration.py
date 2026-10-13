"""What only a live PostgreSQL with pgvector can answer about the migration.

Nothing here is mocked. The migration runs for real, against the database the
service ships against, and only the things a stub would hide are asserted: an
index built with the wrong operator class, a constraint that never reached the
DDL, and a `downgrade` that does not actually undo `upgrade`.

Deliberately not asserted here: the shape of the tables. That is the
migration's business, and the models are the authority on it — a second copy of
the schema in this file goes stale the next time either changes, which is
exactly what it did.

``tests/conftest.py`` pins ``POSTGRES_DSN`` to the pgvector service in
``docker-compose.test.yml`` before any of this is imported, and
``migrations/env.py`` reads that same setting, so the database this module
empties is always the container's — never a developer's.
"""

from __future__ import annotations

from pathlib import Path
from typing import TYPE_CHECKING
from uuid import UUID, uuid4

import pytest
from alembic import command
from alembic.config import Config as AlembicConfig
from sqlalchemy import Connection, Engine, create_engine, insert, text
from sqlalchemy.exc import IntegrityError

from config import config
from database.models import UserFaceEmbedding

if TYPE_CHECKING:
    from collections.abc import Iterator

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]
EMBEDDING_INDEX = "ix_user_face_embeddings_hnsw"
EMBEDDING_DIM = 128


def _reset_database(engine: Engine) -> None:
    """Empty the database: no tables, no extension, no alembic history.

    Starting from nothing is what lets the tests below assert that the
    migration *creates* the schema rather than finding it lying around.
    """
    with engine.begin() as connection:
        connection.execute(text("DROP SCHEMA public CASCADE"))
        connection.execute(text("CREATE SCHEMA public"))


def _index_definitions(engine: Engine) -> dict[str, str]:
    """Every index in the public schema, by name, as PostgreSQL deparses it."""
    with engine.connect() as connection:
        rows = connection.execute(
            text("SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = 'public'")
        )
        return {row.indexname: row.indexdef for row in rows}


def _embedding_row(user_id: UUID, dimensions: int = EMBEDDING_DIM) -> dict[str, object]:
    """Values for every NOT NULL column of ``user_face_embeddings``."""
    return {
        "user_id": user_id,
        "embedding": [0.5] * dimensions,
        "model_name": "dlib_face_recognition_resnet_model_v1",
        "model_version": "1.0",
        "preprocessing_version": "1.0",
    }


@pytest.fixture(scope="module")
def engine() -> Iterator[Engine]:
    """A synchronous engine on the DSN the migration itself runs on."""
    engine = create_engine(str(config.postgres_dsn))
    yield engine
    engine.dispose()


@pytest.fixture(scope="module")
def alembic_config() -> AlembicConfig:
    """The project's alembic.ini, with ``script_location`` made absolute.

    The relative path in the ini file resolves against the working directory,
    so a pytest started from anywhere else would otherwise migrate a different
    (or no) revision tree.
    """
    config_ = AlembicConfig(str(SERVICE_ROOT / "alembic.ini"))
    config_.set_main_option("script_location", str(SERVICE_ROOT / "migrations"))
    return config_


@pytest.fixture(scope="module")
def migrated(engine: Engine, alembic_config: AlembicConfig) -> Iterator[Engine]:
    """The database at head, built from an empty one and emptied again after."""
    _reset_database(engine)
    command.upgrade(alembic_config, "head")
    yield engine
    _reset_database(engine)


@pytest.fixture
def connection(migrated: Engine) -> Iterator[Connection]:
    """A connection to the migrated database whose work is always rolled back."""
    with migrated.connect() as connection:
        yield connection
        connection.rollback()


def test_embedding_index_is_hnsw_over_cosine_distance(migrated: Engine) -> None:
    """Cosine, HNSW, and nowhere L2.

    The operator class is the one silent failure in this schema: a wrong one
    does not produce wrong answers, it produces a sequential scan — every match
    still correct, and nothing else in the suite would notice the search got
    slower.
    """
    definitions = _index_definitions(migrated)

    assert EMBEDDING_INDEX in definitions
    assert "USING hnsw" in definitions[EMBEDDING_INDEX]
    assert "vector_cosine_ops" in definitions[EMBEDDING_INDEX]
    assert not [ddl for ddl in definitions.values() if "vector_l2_ops" in ddl]


def test_check_constraint_refuses_a_127_dimension_embedding(connection: Connection) -> None:
    """The constraint refuses a vector that is not 128 long.

    ``vector(128)`` already refuses a 127-dimensional value, so the constraint
    would look like decoration if the column were left alone. Dropping the
    column's own dimension inside this transaction — which the rollback at
    teardown undoes — leaves the named constraint as the only thing standing,
    and so this fails on the constraint rather than on the column type.
    """
    connection.execute(text("ALTER TABLE user_face_embeddings ALTER COLUMN embedding TYPE vector"))

    with pytest.raises(IntegrityError, match="ck_embedding_dim"):
        connection.execute(insert(UserFaceEmbedding).values(**_embedding_row(uuid4(), 127)))


@pytest.mark.usefixtures("migrated")
def test_downgrade_then_upgrade_round_trip_succeeds(
    alembic_config: AlembicConfig,
) -> None:
    """``upgrade → downgrade → upgrade``, on the one database.

    The second upgrade is the assertion. ``drop_table`` does not drop the
    ``job_status`` type the table's column created, so a ``downgrade`` that
    forgets it leaves the type behind and PostgreSQL refuses to create it
    again: "type job_status already exists". A downgrade that cannot be
    followed by an upgrade is a rollback that cannot be deployed.
    """
    command.downgrade(alembic_config, "base")
    command.upgrade(alembic_config, "head")
