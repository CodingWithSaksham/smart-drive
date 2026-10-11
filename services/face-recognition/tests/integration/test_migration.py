"""The schema, asserted against a live PostgreSQL with pgvector.

Nothing here is mocked. The migration runs for real, and the result is read
back out of the catalogs with plain queries, because the failures worth
catching are the ones a stub would hide: an extension that was never created,
an index built with the wrong operator class, a constraint that never reached
the DDL.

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
from alembic.script import ScriptDirectory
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

# The two tables revision 001 owns, and the three the design it replaces left
# behind. The service has never shipped, so replacing the revision outright
# needs no data migration.
MIGRATED_TABLES = ("processed_jobs", "user_face_embeddings")
REPLACED_TABLES = ("event_faces", "event_photos", "user_profiles")

# Every column as (what `format_type` prints, nullable). The formatted type is
# what carries the vector's declared dimension — information_schema.data_type
# reports every user-defined type as the same "USER-DEFINED". Nullability is
# here because NULL satisfies a CHECK, so a nullable `embedding` would be a
# vector that ck_embedding_dim never looked at.
EXPECTED_COLUMNS = {
    "user_face_embeddings": {
        "user_id": ("uuid", False),
        "embedding": (f"vector({EMBEDDING_DIM})", False),
        "model_name": ("text", False),
        "model_version": ("text", False),
        "preprocessing_version": ("text", False),
        "created_at": ("timestamp with time zone", False),
        "updated_at": ("timestamp with time zone", False),
    },
    "processed_jobs": {
        "job_key": ("text", False),
        "event_id": ("text", False),
        "photo_id": ("text", False),
        "status": ("text", False),
        # Both are written later: the result id once the match is published,
        # the timestamp once it has been.
        "result_id": ("text", True),
        "received_at": ("timestamp with time zone", False),
        "completed_at": ("timestamp with time zone", True),
    },
}

EXPECTED_PRIMARY_KEYS = {
    "user_face_embeddings": ["user_id"],
    "processed_jobs": ["job_key"],
}


def _reset_database(engine: Engine) -> None:
    """Empty the database: no tables, no extension, no alembic history.

    Starting from nothing is what lets the tests below assert that the
    migration *creates* the schema rather than finding it lying around.
    """
    with engine.begin() as connection:
        connection.execute(text("DROP SCHEMA public CASCADE"))
        connection.execute(text("CREATE SCHEMA public"))


def _public_tables(engine: Engine) -> set[str]:
    with engine.connect() as connection:
        rows = connection.execute(
            text("SELECT tablename FROM pg_tables WHERE schemaname = 'public'")
        )
        return {row.tablename for row in rows}


def _columns(engine: Engine, table: str) -> dict[str, tuple[str, bool]]:
    """Column name -> (the type PostgreSQL prints for it, nullable)."""
    query = text(
        """
        SELECT a.attname AS column_name,
               format_type(a.atttypid, a.atttypmod) AS column_type,
               a.attnotnull AS not_null
        FROM pg_attribute a
        WHERE a.attrelid = to_regclass(:table)
          AND a.attnum > 0
          AND NOT a.attisdropped
        ORDER BY a.attnum
        """
    )
    with engine.connect() as connection:
        return {
            row.column_name: (row.column_type, not row.not_null)
            for row in connection.execute(query, {"table": table})
        }


def _primary_key(engine: Engine, table: str) -> list[str]:
    """The primary key's columns, in key order."""
    query = text(
        """
        SELECT kcu.column_name
        FROM information_schema.table_constraints tc
        JOIN information_schema.key_column_usage kcu
          ON kcu.constraint_name = tc.constraint_name
         AND kcu.constraint_schema = tc.constraint_schema
        WHERE tc.table_schema = 'public'
          AND tc.table_name = :table
          AND tc.constraint_type = 'PRIMARY KEY'
        ORDER BY kcu.ordinal_position
        """
    )
    with engine.connect() as connection:
        return [row.column_name for row in connection.execute(query, {"table": table})]


def _index_definitions(engine: Engine) -> dict[str, str]:
    """Every index in the public schema, by name, as PostgreSQL deparses it."""
    with engine.connect() as connection:
        rows = connection.execute(
            text("SELECT indexname, indexdef FROM pg_indexes WHERE schemaname = 'public'")
        )
        return {row.indexname: row.indexdef for row in rows}


def _check_constraints(engine: Engine, table: str) -> dict[str, str]:
    """The table's CHECK constraints, by name, as PostgreSQL deparses them."""
    query = text(
        """
        SELECT c.conname AS constraint_name,
               pg_get_constraintdef(c.oid) AS definition
        FROM pg_constraint c
        WHERE c.conrelid = to_regclass(:table) AND c.contype = 'c'
        """
    )
    with engine.connect() as connection:
        return {
            row.constraint_name: row.definition
            for row in connection.execute(query, {"table": table})
        }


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


def test_migration_creates_only_the_two_service_tables(migrated: Engine) -> None:
    # alembic's own bookkeeping table is the only other thing allowed in here.
    assert _public_tables(migrated) == {*MIGRATED_TABLES, "alembic_version"}


def test_tables_of_the_replaced_design_are_gone(migrated: Engine) -> None:
    assert not set(REPLACED_TABLES) & _public_tables(migrated)


@pytest.mark.parametrize(("table", "expected"), EXPECTED_COLUMNS.items())
def test_columns_types_and_nullability(
    migrated: Engine, table: str, expected: dict[str, tuple[str, bool]]
) -> None:
    assert _columns(migrated, table) == expected


@pytest.mark.parametrize(("table", "expected"), EXPECTED_PRIMARY_KEYS.items())
def test_primary_keys(migrated: Engine, table: str, expected: list[str]) -> None:
    assert _primary_key(migrated, table) == expected


def test_user_id_primary_key_holds_one_embedding_per_user(connection: Connection) -> None:
    """The primary key *is* the "one active embedding per user" rule."""
    row = _embedding_row(uuid4())

    connection.execute(insert(UserFaceEmbedding).values(**row))
    with pytest.raises(IntegrityError, match="user_face_embeddings_pkey"):
        connection.execute(insert(UserFaceEmbedding).values(**row))


def test_embedding_index_is_hnsw_over_cosine_distance(migrated: Engine) -> None:
    definition = _index_definitions(migrated).get(EMBEDDING_INDEX)

    assert definition is not None, f"{EMBEDDING_INDEX} is missing"
    assert "USING hnsw" in definition
    # Cosine only: an L2 index here would rank the same faces differently from
    # the query the matcher runs.
    assert "vector_cosine_ops" in definition


def test_no_index_uses_the_l2_operator_class(migrated: Engine) -> None:
    l2_indexes = {
        name for name, ddl in _index_definitions(migrated).items() if "vector_l2_ops" in ddl
    }

    assert l2_indexes == set()


def test_the_only_check_constraint_pins_the_embedding_dimension(migrated: Engine) -> None:
    constraints = _check_constraints(migrated, "user_face_embeddings")

    assert list(constraints) == ["ck_embedding_dim"]
    assert "vector_dims(embedding) = 128" in constraints["ck_embedding_dim"]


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


def test_check_constraint_accepts_a_128_dimension_embedding(connection: Connection) -> None:
    user_id = uuid4()

    connection.execute(insert(UserFaceEmbedding).values(**_embedding_row(user_id)))
    stored = connection.execute(
        text("SELECT vector_dims(embedding) FROM user_face_embeddings WHERE user_id = :user_id"),
        {"user_id": user_id},
    ).scalar_one()

    assert stored == EMBEDDING_DIM


def test_database_is_at_the_head_of_the_revision_chain(
    migrated: Engine, alembic_config: AlembicConfig
) -> None:
    """``upgrade head`` walked the chain and stamped where it arrived."""
    head = ScriptDirectory.from_config(alembic_config).get_current_head()
    with migrated.connect() as connection:
        stamped = connection.execute(text("SELECT version_num FROM alembic_version")).scalar_one()

    assert head is not None
    assert stamped == head


def test_downgrade_removes_the_tables_and_upgrade_brings_them_back(
    migrated: Engine, alembic_config: AlembicConfig
) -> None:
    command.downgrade(alembic_config, "base")
    try:
        assert not set(MIGRATED_TABLES) & _public_tables(migrated)
    finally:
        # Leave the database at head whatever the assertion above decided, so a
        # failure here is the only one reported.
        command.upgrade(alembic_config, "head")

    assert set(MIGRATED_TABLES) <= _public_tables(migrated)
