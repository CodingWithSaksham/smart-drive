"""The embedding index's two operations, against a live PostgreSQL with pgvector.

The database is real because the behaviour *is* the database's: one row per user
is the primary key plus an ``ON CONFLICT`` clause, the ordering is cosine
distance as pgvector computes it, and "incompatible" is a fact about what is
stored rather than about what a stub returns.

The vectors are picked so every distance from the query ``[1, 0, …, 0]`` is an
exact fraction: ``[4, 3]`` is at ``1 - 4/5``, ``[3, 4]`` at ``1 - 3/5``,
``[0, 1]`` at ``1 - 0`` and ``[-3, 4]`` at ``1 + 3/5``. The expected order is
therefore worked out by hand instead of being read back out of the query it is
checking.

This module runs the migration in its own setup: ``test_migration.py`` sorts
before it and its module-scoped teardown drops the schema and the ``vector``
extension, so a test that assumed a database left behind by another module would
pass alone and fail in the suite. ``tests/conftest.py`` pins ``POSTGRES_DSN`` to
the pgvector service in ``docker-compose.test.yml`` before any of this is
imported.
"""

from __future__ import annotations

from typing import TYPE_CHECKING
from uuid import UUID, uuid4

import pytest
from conftest import build_schema_from_scratch
from sqlalchemy import func, select, text
from sqlalchemy.exc import SQLAlchemyError

from config import config
from database.models import UserFaceEmbedding
from database.repositories import IncompatibleVectorError, nearest_users, upsert_embedding
from database.session import STATEMENT_TIMEOUT_SECONDS, create_engine, create_session_factory

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Sequence

    from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession

pytestmark = pytest.mark.integration

EMBEDDING_DIM = 128

MODEL_NAME = "dlib_face_recognition_resnet_model_v1"
MODEL_VERSION = "1.0"
PREPROCESSING_VERSION = "1.0"


def vector(*components: float) -> list[float]:
    """A 128-dimensional vector whose first components are given, zeros after."""
    return [*components, *([0.0] * (EMBEDDING_DIM - len(components)))]


# The query every search below runs, and the stored vectors with the cosine
# distance each one is from it (`distance = 1 - cos`, and each cosine is an
# exact fraction of the query).
QUERY = vector(1.0)
IDENTICAL = vector(1.0)  # cos 1    → 0.0
FOUR_FIFTHS = vector(4.0, 3.0)  # cos 4/5  → 0.2
THREE_FIFTHS = vector(3.0, 4.0)  # cos 3/5  → 0.4
ORTHOGONAL = vector(0.0, 1.0)  # cos 0    → 1.0
OPPOSITE = vector(-3.0, 4.0)  # cos -3/5 → 1.6


@pytest.fixture(scope="module", autouse=True)
def migrated() -> None:
    """Build the schema from an empty database — see ``tests/conftest.py``."""
    build_schema_from_scratch()


@pytest.fixture
async def engine() -> AsyncIterator[AsyncEngine]:
    """An engine per test: a psycopg connection belongs to the loop that made it."""
    engine = create_engine(str(config.postgres_dsn))
    try:
        yield engine
    finally:
        await engine.dispose()


@pytest.fixture
async def session(engine: AsyncEngine) -> AsyncIterator[AsyncSession]:
    """A session on an empty table, so each test states every row it needs."""
    async with create_session_factory(engine)() as session:
        await session.execute(text("TRUNCATE user_face_embeddings"))
        await session.commit()
        yield session


async def register(
    session: AsyncSession,
    user_id: UUID,
    embedding: Sequence[float],
    *,
    model_name: str = MODEL_NAME,
    model_version: str = MODEL_VERSION,
    preprocessing_version: str = PREPROCESSING_VERSION,
) -> None:
    """One registration, with the model identity only the tests that vary it pass."""
    await upsert_embedding(
        session,
        user_id,
        embedding,
        model_name=model_name,
        model_version=model_version,
        preprocessing_version=preprocessing_version,
    )


async def matches(session: AsyncSession, *, k: int = 10, max_distance: float = 2.0) -> list:
    """The search the matcher runs, for the identity the tests register under."""
    return await nearest_users(
        session,
        QUERY,
        model_name=MODEL_NAME,
        model_version=MODEL_VERSION,
        preprocessing_version=PREPROCESSING_VERSION,
        k=k,
        max_distance=max_distance,
    )


@pytest.fixture
async def placed(session: AsyncSession) -> dict[str, UUID]:
    """Four users, inserted farthest-first so the order cannot come from insertion."""
    users = {
        "opposite": uuid4(),
        "three_fifths": uuid4(),
        "four_fifths": uuid4(),
        "identical": uuid4(),
    }
    for name, embedding in (
        ("opposite", OPPOSITE),
        ("three_fifths", THREE_FIFTHS),
        ("four_fifths", FOUR_FIFTHS),
        ("identical", IDENTICAL),
    ):
        await register(session, users[name], embedding)
    return users


# ── upsert_embedding ──────────────────────────────────────────────────────────


async def test_upsert_inserts_a_row_on_first_registration(session: AsyncSession) -> None:
    user_id = uuid4()

    await register(session, user_id, FOUR_FIFTHS)

    stored = (
        await session.execute(
            select(
                UserFaceEmbedding.model_name,
                UserFaceEmbedding.model_version,
                UserFaceEmbedding.preprocessing_version,
                UserFaceEmbedding.embedding,
            ).where(UserFaceEmbedding.user_id == user_id)
        )
    ).one()
    assert stored.model_name == MODEL_NAME
    assert stored.model_version == MODEL_VERSION
    assert stored.preprocessing_version == PREPROCESSING_VERSION
    assert len(stored.embedding) == EMBEDDING_DIM
    assert stored.embedding[:2] == pytest.approx([4.0, 3.0])


async def test_upsert_replaces_the_previous_embedding_in_place(session: AsyncSession) -> None:
    """A second registration is a replacement, not a second row."""
    user_id = uuid4()

    await register(session, user_id, ORTHOGONAL)
    first = (
        await session.execute(
            select(UserFaceEmbedding.created_at, UserFaceEmbedding.updated_at).where(
                UserFaceEmbedding.user_id == user_id
            )
        )
    ).one()
    await register(session, user_id, FOUR_FIFTHS, preprocessing_version="2.0")

    rows = (
        await session.execute(
            select(
                UserFaceEmbedding.embedding,
                UserFaceEmbedding.preprocessing_version,
                UserFaceEmbedding.created_at,
                UserFaceEmbedding.updated_at,
            ).where(UserFaceEmbedding.user_id == user_id)
        )
    ).all()
    assert len(rows) == 1
    assert rows[0].embedding[:2] == pytest.approx([4.0, 3.0])  # the newer vector
    assert rows[0].preprocessing_version == "2.0"  # and the newer identity
    # The row is the same row: it was first registered when it was.
    assert rows[0].created_at == first.created_at
    assert rows[0].updated_at >= first.updated_at
    assert (await session.scalar(select(func.count()).select_from(UserFaceEmbedding))) == 1


async def test_upsert_is_committed_before_it_returns(
    session: AsyncSession, engine: AsyncEngine
) -> None:
    """Another session sees the row, so the write outlives the caller's session."""
    user_id = uuid4()

    await register(session, user_id, FOUR_FIFTHS)

    async with create_session_factory(engine)() as other:
        stored = await other.scalar(
            select(func.count())
            .select_from(UserFaceEmbedding)
            .where(UserFaceEmbedding.user_id == user_id)
        )
    assert stored == 1


# ── nearest_users ─────────────────────────────────────────────────────────────


async def test_nearest_users_orders_by_ascending_cosine_distance(
    session: AsyncSession, placed: dict[str, UUID]
) -> None:
    found = await matches(session)

    assert [user_id for user_id, _ in found] == [
        placed["identical"],
        placed["four_fifths"],
        placed["three_fifths"],
        placed["opposite"],
    ]
    # 1 - 1, 1 - 4/5, 1 - 3/5, 1 - (-3/5), computed by hand.
    assert [distance for _, distance in found] == pytest.approx([0.0, 0.2, 0.4, 1.6])


async def test_a_match_carries_only_a_user_id_and_a_distance(session: AsyncSession) -> None:
    """The embedding itself never leaves the database."""
    user_id = uuid4()
    await register(session, user_id, FOUR_FIFTHS)

    found = await matches(session)

    assert found == [(user_id, pytest.approx(0.2))]
    # Two elements each: a longer row would carry the stored vector, and this
    # unpacking would fail on it.
    for matched_user_id, distance in found:
        assert isinstance(matched_user_id, UUID)
        assert isinstance(distance, float)


async def test_max_distance_excludes_rows_beyond_it(
    session: AsyncSession, placed: dict[str, UUID]
) -> None:
    found = await matches(session, k=10, max_distance=0.3)

    # Four-fifths (0.2) is inside, three-fifths (0.4) is not.
    assert [user_id for user_id, _ in found] == [placed["identical"], placed["four_fifths"]]


async def test_k_limits_the_number_of_matches(
    session: AsyncSession, placed: dict[str, UUID]
) -> None:
    found = await matches(session, k=2)

    assert [user_id for user_id, _ in found] == [placed["identical"], placed["four_fifths"]]


async def test_k_and_max_distance_are_both_honoured(
    session: AsyncSession, placed: dict[str, UUID]
) -> None:
    # k alone would return three and max_distance alone would return two, so
    # three rows exist that both bounds have an opinion about.
    within_both = await matches(session, k=3, max_distance=0.3)

    assert [user_id for user_id, _ in within_both] == [placed["identical"], placed["four_fifths"]]

    # And the other way round: the distance would allow two, k allows one.
    nearest = await matches(session, k=1, max_distance=0.3)

    assert [user_id for user_id, _ in nearest] == [placed["identical"]]


async def test_rows_of_another_model_name_are_excluded(session: AsyncSession) -> None:
    ours, theirs = uuid4(), uuid4()
    await register(session, ours, FOUR_FIFTHS)
    # Stored under another model and closer than anything ours: it would rank
    # first if the filter were not applied.
    await register(session, theirs, IDENTICAL, model_name="some_other_model")

    found = await matches(session)

    assert [user_id for user_id, _ in found] == [ours]


async def test_rows_of_another_model_version_are_excluded(session: AsyncSession) -> None:
    ours, theirs = uuid4(), uuid4()
    await register(session, ours, FOUR_FIFTHS)
    await register(session, theirs, IDENTICAL, model_version="2.0")

    found = await matches(session)

    assert [user_id for user_id, _ in found] == [ours]


async def test_rows_of_another_preprocessing_version_are_excluded(session: AsyncSession) -> None:
    """A preprocessing change moves the vectors, so those rows are not candidates."""
    ours, theirs = uuid4(), uuid4()
    await register(session, ours, FOUR_FIFTHS)
    await register(session, theirs, IDENTICAL, preprocessing_version="2.0")

    found = await matches(session)

    assert [user_id for user_id, _ in found] == [ours]


async def test_a_table_without_the_requested_version_raises(session: AsyncSession) -> None:
    """Stored vectors from another encoding are an error, not an empty answer."""
    await register(session, uuid4(), IDENTICAL, model_version="2.0")

    with pytest.raises(IncompatibleVectorError, match=r"model_version='1\.0'"):
        await matches(session)


async def test_a_table_without_the_requested_preprocessing_version_raises(
    session: AsyncSession,
) -> None:
    await register(session, uuid4(), IDENTICAL, preprocessing_version="2.0")

    with pytest.raises(IncompatibleVectorError, match=r"preprocessing_version='1\.0'"):
        await matches(session)


async def test_an_empty_table_returns_no_matches(session: AsyncSession) -> None:
    """Nobody has registered yet — a valid empty result, never an error."""
    assert await matches(session) == []


async def test_rows_all_beyond_max_distance_return_no_matches(session: AsyncSession) -> None:
    """Compatible rows that are simply too far are an empty result, not an error."""
    await register(session, uuid4(), OPPOSITE)

    assert await matches(session, max_distance=0.5) == []


# ── the engine's ceilings ─────────────────────────────────────────────────────


async def test_a_statement_that_outlives_the_timeout_is_cut_off(engine: AsyncEngine) -> None:
    """Every statement the engine runs is bounded, and the bound reaches the driver.

    A query that never returns holds whatever is awaiting it — a request, a job,
    the readiness probe — and nothing else in this service bounds one. The
    ceiling is a libpq connection option, so it is applied by the driver to every
    statement on every connection rather than remembered at each call site; what
    this measures is that it is really on the wire, not that a keyword was
    passed. The failure is a ``SQLAlchemyError``, which is the class the worker
    classifies as transient: the message goes back on the queue rather than being
    dropped by a job that could not finish.

    The engine is built with a one-second ceiling against a three-second sleep,
    so the assertion costs a second instead of the fifteen the shipped default
    would need.
    """
    bounded = create_engine(str(config.postgres_dsn), statement_timeout_seconds=1)
    try:
        async with bounded.connect() as connection:
            with pytest.raises(SQLAlchemyError, match="statement timeout"):
                await connection.execute(text("SELECT pg_sleep(3)"))
    finally:
        await bounded.dispose()


async def test_the_engine_the_service_builds_carries_the_timeout(
    engine: AsyncEngine,
) -> None:
    """The shipped ceiling is on by default, because both entrypoints build bare engines.

    ``main.lifespan`` and ``worker._serve_jobs`` both call ``create_engine(dsn)``
    with no ceiling of their own, so a default here is not a convenience: it is
    the only thing standing between a hung statement and a worker that never
    polls again. Read back from the connection's own settings rather than from
    the argument that produced it.
    """
    async with engine.connect() as connection:
        setting = await connection.scalar(
            text("SELECT setting FROM pg_settings WHERE name = 'statement_timeout'")
        )

    assert setting == str(STATEMENT_TIMEOUT_SECONDS * 1000)
    assert setting != "0", "zero is no timeout at all"


async def test_a_connection_that_died_is_replaced_rather_than_handed_out() -> None:
    """A pooled connection whose backend has gone is replaced at checkout.

    This is the failure ``pool_pre_ping`` was turned on for, and it is exercised
    rather than asserted on the flag: the pool takes a connection, the backend
    behind it is terminated from a *separate* engine — the shape a database
    restart leaves behind — and the next checkout has to succeed anyway. Without
    the check the same sequence fails with ``OperationalError`` and the pool
    hands the corpse to the next caller, which is a 500 for a request and a 503
    from ``/ready`` until something else evicts it.

    The engine is built here rather than taken from the shared fixture: the
    fixture's pool is other tests', and terminating one of its backends would
    make their order matter.
    """
    subject = create_engine(str(config.postgres_dsn))
    killer = create_engine(str(config.postgres_dsn))
    try:
        async with subject.connect() as connection:
            pid = await connection.scalar(text("SELECT pg_backend_pid()"))

        async with killer.connect() as connection:
            assert await connection.scalar(text("SELECT pg_terminate_backend(:pid)"), {"pid": pid})

        async with subject.connect() as connection:
            assert await connection.scalar(text("SELECT 1")) == 1
    finally:
        await subject.dispose()
        await killer.dispose()
