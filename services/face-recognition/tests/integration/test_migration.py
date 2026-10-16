"""What only a live PostgreSQL with pgvector can answer about the migration.

Nothing here is mocked. The migration runs for real, against the database the
service ships against, and only the things a stub would hide are asserted: an
index built with the wrong operator class, a constraint that never reached the
DDL, and a `downgrade` that does not actually undo `upgrade`.

Deliberately not asserted here: the shape of the tables. That is the
migration's business, and the models are the authority on it — a second copy of
the schema in this file goes stale the next time either changes, which is
exactly what it did. The width of the two vector columns is the one exception,
and it is not a copy of anything: it is a claim about what ``alembic upgrade
head`` builds, which only a database can answer.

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
from database.models import EventFace, UserFaceEmbedding

if TYPE_CHECKING:
    from collections.abc import Iterator

pytestmark = pytest.mark.integration

SERVICE_ROOT = Path(__file__).resolve().parents[2]
EMBEDDING_INDEX = "ix_user_face_embeddings_hnsw"
EMBEDDING_DIM = 128

# Revision `002`'s table, and the names the paths that will use it reach for:
# the HNSW index the scan's top-`k` query needs, the two B-tree indexes the
# replacement and the deletion paths, and the dimension CHECK the writer's own
# tests read a violation of. Literals, because they are what the tests assert.
EVENT_FACE_TABLE = "event_faces"
EVENT_FACE_INDEX = "ix_event_faces_hnsw"
EVENT_FACE_PHOTO_INDEX = "ix_event_faces_photo_id"
EVENT_FACE_EVENT_INDEX = "ix_event_faces_event_id"
EVENT_FACE_DIM_CONSTRAINT = "ck_event_faces_embedding_dim"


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


def _table_names(engine: Engine) -> set[str]:
    """Every table in the public schema, by name.

    Read for the one question a downgrade is asked: whether the table it was
    supposed to drop is still there. ``alembic_version`` is in the answer, so
    "nothing at all" is never what a database downgraded to base reports.
    """
    with engine.connect() as connection:
        rows = connection.execute(
            text("SELECT tablename FROM pg_tables WHERE schemaname = 'public'")
        )
        return {row.tablename for row in rows}


def _embedding_row(user_id: UUID, dimensions: int = EMBEDDING_DIM) -> dict[str, object]:
    """Values for every NOT NULL column of ``user_face_embeddings``."""
    return {
        "user_id": user_id,
        "embedding": [0.5] * dimensions,
        "model_name": "dlib_face_recognition_resnet_model_v1",
        "model_version": "1.0",
        "preprocessing_version": "1.0",
    }


def _event_face_row(dimensions: int = EMBEDDING_DIM) -> dict[str, object]:
    """Values for every column of ``event_faces`` the insert has to supply.

    ``id`` and ``created_at`` are deliberately absent: the model's default and
    the column's server default are what a writer relies on, so leaving them out
    is what exercises both.
    """
    return {
        "event_id": str(uuid4()),
        "photo_id": str(uuid4()),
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


# ── the width a fresh database is built with ──────────────────────────────────


def test_the_chain_builds_every_vector_column_at_the_encoder_s_width(migrated: Engine) -> None:
    """The width of the columns ``upgrade head`` builds, read from what it built.

    Until ``002`` existed this was asserted in ``tests/unit/test_vector_compatibility.py``,
    and it could be: ``001`` was the whole schema, so the file could load that one
    revision, read its ``EMBEDDING_DIM`` and know the width a fresh database got.
    That premise is what the second revision ends, and with it the assertion's
    home — what a fresh database builds is the chain's DDL, and a revision that
    *alters* a column is not visible in any revision's constants at all. So the
    declared type is read where it exists, for both vector columns: the one
    ``001`` builds and the one ``002`` does.
    """
    with migrated.connect() as connection:
        rows = connection.execute(
            text(
                "SELECT attrelid::regclass::text AS table_name, "
                "format_type(atttypid, atttypmod) AS column_type "
                "FROM pg_attribute "
                "WHERE attname = 'embedding' AND attnum > 0 AND NOT attisdropped "
                "AND attrelid IN ('user_face_embeddings'::regclass, 'event_faces'::regclass)"
            )
        ).all()

    assert {row.table_name: row.column_type for row in rows} == {
        "user_face_embeddings": f"vector({EMBEDDING_DIM})",
        "event_faces": f"vector({EMBEDDING_DIM})",
    }


# ── event_faces, the table a late registration is scanned against ─────────────


def test_event_face_index_is_hnsw_over_cosine_distance(migrated: Engine) -> None:
    """Cosine, HNSW, and nowhere L2 — the same silent failure, on the new table.

    A wrong operator class does not produce a wrong answer, it produces a
    sequential scan: the scan's top-``k`` query is index-eligible only while it
    orders by the distance this class provides, so every match stays correct and
    only the scan's cost says the class was wrong.
    """
    definitions = _index_definitions(migrated)

    assert EVENT_FACE_INDEX in definitions
    assert "USING hnsw" in definitions[EVENT_FACE_INDEX]
    assert "vector_cosine_ops" in definitions[EVENT_FACE_INDEX]
    # Over every index, not just this one: 002 adds the schema's second vector
    # column, and PostgreSQL deparses the operator class into the definition, so
    # an L2 index anywhere is a scan ranking by the wrong distance.
    assert not [ddl for ddl in definitions.values() if "vector_l2_ops" in ddl]


def test_event_face_indexes_cover_the_photo_and_the_event(migrated: Engine) -> None:
    """The two B-tree indexes, which are not the scan's.

    The HNSW index ranks; these two look up. ``photo_id`` is the replacement
    path's lookup — a redelivered job's rows are deleted and re-inserted, so
    finding them must not read every face ever stored — and ``event_id`` is a
    deletion's. Nothing in this service queries either yet, so a migration that
    spelled one differently would go unnoticed until the path that uses it
    existed, and then as a sequential scan.
    """
    definitions = _index_definitions(migrated)

    assert EVENT_FACE_PHOTO_INDEX in definitions
    assert EVENT_FACE_EVENT_INDEX in definitions
    assert "(photo_id)" in definitions[EVENT_FACE_PHOTO_INDEX]
    assert "(event_id)" in definitions[EVENT_FACE_EVENT_INDEX]


def test_event_faces_hold_a_128_dimension_embedding(connection: Connection) -> None:
    """The table takes the encoder's vectors, and only at that length.

    The inserted row is also what says the table and the model agree: the
    columns the writer will fill are the ones the migration created, under the
    names it created them with, and ``id`` and ``created_at`` are the defaults
    rather than values the insert supplied.

    The 127-dimensional insert is the assertion about the length, and the
    column's own ``vector(128)`` would refuse it first — so the column is
    widened inside this transaction, which the rollback at teardown undoes,
    leaving ``ck_event_faces_embedding_dim`` as the only thing standing. The
    constraint is named because the writer's own tests read a violation of it to
    tell a refused write from a failed one.
    """
    connection.execute(insert(EventFace).values(**_event_face_row()))

    connection.execute(text("ALTER TABLE event_faces ALTER COLUMN embedding TYPE vector"))

    with pytest.raises(IntegrityError, match=EVENT_FACE_DIM_CONSTRAINT):
        connection.execute(insert(EventFace).values(**_event_face_row(127)))


def test_downgrade_then_upgrade_round_trip_succeeds(
    alembic_config: AlembicConfig,
    migrated: Engine,
) -> None:
    """``upgrade → downgrade → upgrade``, on the one database.

    The second upgrade is the assertion. ``drop_table`` does not drop the
    ``job_status`` type the table's column created, so a ``downgrade`` that
    forgets it leaves the type behind and PostgreSQL refuses to create it
    again: "type job_status already exists". A downgrade that cannot be
    followed by an upgrade is a rollback that cannot be deployed.

    Revision ``002`` rides the same trip, and the table is asserted either side
    of it: a ``downgrade`` that leaves ``event_faces`` standing fails the second
    upgrade with "relation event_faces already exists", and one that drops more
    than it created fails the upgrade's own create.
    """
    command.downgrade(alembic_config, "base")
    assert EVENT_FACE_TABLE not in _table_names(migrated)

    command.upgrade(alembic_config, "head")
    assert EVENT_FACE_TABLE in _table_names(migrated)
