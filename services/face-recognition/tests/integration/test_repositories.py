"""The embedding index and the face writer, against a live PostgreSQL with pgvector.

The database is real because the behaviour *is* the database's: one row per user
is the primary key plus an ``ON CONFLICT`` clause, the ordering is cosine
distance as pgvector computes it, and "incompatible" is a fact about what is
stored rather than about what a stub returns. The face writer is the same kind
of fact one step further on: its delete and its insert are one transaction
because PostgreSQL says so, and only a database can answer whether a refused
insert left the photograph the rows it had.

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

import asyncio
import time
from typing import TYPE_CHECKING, Any
from uuid import UUID, uuid4

import pytest
from conftest import build_schema_from_scratch
from sqlalchemy import func, select, text
from sqlalchemy.exc import DataError, SQLAlchemyError
from sqlalchemy.ext.asyncio import AsyncSession

from config import config
from database.models import EventFace, UserFaceEmbedding
from database.repositories import (
    IncompatibleVectorError,
    nearest_event_faces,
    nearest_users,
    replace_event_faces,
    upsert_embedding,
)
from database.session import STATEMENT_TIMEOUT_SECONDS, create_engine, create_session_factory

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Sequence

    import numpy as np
    from numpy.typing import NDArray
    from sqlalchemy import Row
    from sqlalchemy.ext.asyncio import AsyncEngine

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
    """A session on empty tables, so each test states every row it needs."""
    async with create_session_factory(engine)() as session:
        await session.execute(text("TRUNCATE user_face_embeddings, event_faces"))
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


async def scan(session: AsyncSession, *, k: int = 10) -> list[tuple[str, str, float]]:
    """One probe of the scan, for the identity the tests store faces under."""
    return await nearest_event_faces(
        session,
        QUERY,
        model_name=MODEL_NAME,
        model_version=MODEL_VERSION,
        preprocessing_version=PREPROCESSING_VERSION,
        k=k,
    )


async def store_faces(
    session: AsyncSession,
    photo_id: str,
    embeddings: Sequence[Sequence[float] | NDArray[np.floating]],
    *,
    event_id: str | None = None,
    model_name: str = MODEL_NAME,
    model_version: str = MODEL_VERSION,
    preprocessing_version: str = PREPROCESSING_VERSION,
) -> None:
    """One replacement of a photograph's faces, with the identity only the tests that vary it pass.

    ``event_id`` defaults to a fresh one, because most of what is asserted here
    is about the photograph's rows: the event is denormalised onto them and is
    not part of what the replacement is scoped by.
    """
    await replace_event_faces(
        session,
        event_id=str(uuid4()) if event_id is None else event_id,
        photo_id=photo_id,
        embeddings=embeddings,
        model_name=model_name,
        model_version=model_version,
        preprocessing_version=preprocessing_version,
    )


async def stored_faces(session: AsyncSession, photo_id: str) -> list[Row[Any]]:
    """Every row stored for one photograph, ordered by id so two reads compare."""
    rows = await session.execute(
        select(
            EventFace.id,
            EventFace.event_id,
            EventFace.embedding,
            EventFace.model_name,
            EventFace.model_version,
            EventFace.preprocessing_version,
            EventFace.created_at,
        )
        .where(EventFace.photo_id == photo_id)
        .order_by(EventFace.id)
    )
    return list(rows.all())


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


# ── two registrations at once ─────────────────────────────────────────────────

# The bound every wait in the concurrency test runs under. Generous on purpose:
# each wait ends the moment the state it is waiting for exists, so a loaded
# machine makes this test slower and never wrong, and the deadline is here to
# fail a race that is actually broken rather than to measure anything.
_RACE_TIMEOUT = 30.0


class _UncommittedSession(AsyncSession):
    """A session whose commit parks until the test releases it.

    ``upsert_embedding`` is one statement and one commit, and two calls started
    from one barrier are not reliably concurrent: the first can commit whole
    before the second has issued its statement, and then the second is merely
    the next writer in a queue — an ordering the database never had to resolve,
    and one any implementation of "last write wins" produces. What makes the
    test below about the database's atomicity is a row that exists and is
    visible to nobody: the first writer's insert has landed, its transaction is
    open, and the second writer's statement is issued against it. Parking the
    commit is what holds that state: ``reached`` is set once the commit has been
    asked for — the statement is in — and the commit itself happens when the
    caller sets ``release``. The events belong to the caller so the handoff is
    something the test waits for rather than something it sleeps at.

    It is an ``AsyncSession`` rather than a wrapper around one: the calls under
    test are handed the type their signatures declare, and the only thing that
    differs from a session built by ``create_session_factory`` is when the
    commit at the end of the statement happens.
    """

    def __init__(
        self, engine: AsyncEngine, *, reached: asyncio.Event, release: asyncio.Event
    ) -> None:
        super().__init__(bind=engine, expire_on_commit=False)
        self.reached = reached
        self.release = release

    async def commit(self) -> None:
        self.reached.set()
        await self.release.wait()
        await super().commit()


async def _await_waiting_on_a_lock(
    session: AsyncSession, pid: int, *, timeout: float = _RACE_TIMEOUT
) -> None:
    """Wait until PostgreSQL reports the backend ``pid`` blocked on a lock.

    Whether the two writers really were in flight together is a fact about their
    two backends, so it is read from the process that serialized them rather
    than inferred from the shape of the calls: a statement competing for a row
    an uncommitted transaction holds is stated as ``wait_event_type = 'Lock'``.
    The loop returns the moment that state exists, so a loaded machine makes it
    slower and never wrong; a writer that never waited fails the test.
    """
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        # A transaction's statistics snapshot is the one it has already read,
        # and ``pg_stat_clear_snapshot`` is the way out of it: without this the
        # poll could keep answering from the state before the other writer
        # blocked. Measured against this deployment's PostgreSQL 18, the
        # backend's state is re-read on every statement anyway; one round trip
        # buys not having to depend on that.
        await session.execute(text("SELECT pg_stat_clear_snapshot()"))
        waiting = await session.scalar(
            text("SELECT wait_event_type FROM pg_stat_activity WHERE pid = :pid"),
            {"pid": pid},
        )
        if waiting == "Lock":
            return
        await asyncio.sleep(0.05)
    pytest.fail(f"backend {pid} was never blocked on a lock within {timeout:.0f}s")


async def test_two_concurrent_registrations_of_one_user_leave_the_second_writer_s_row(
    session: AsyncSession,
) -> None:
    """Two registrations for one user in flight together: one row, and the later writer's.

    ``ON CONFLICT DO UPDATE`` is the rule the one-row promise rests on, and what
    it promises is directional: the writer that loses the insert race does not
    lose its write. Its statement waits on the winner's uncommitted row, re-reads
    it once that transaction has ended, and applies its own values on top — so
    the row carries the *second* writer's embedding and identity, whole. A
    statement that only avoided the duplicate (``ON CONFLICT DO NOTHING``) would
    leave exactly one row too, holding the *first* writer's vector, which is why
    the row count alone is not the assertion: what is asserted is the surviving
    values, which is the half that tells the two apart.

    The writers are put in flight together by the database's own state rather
    than by a sleep. The first is parked with its insert landed and its
    transaction open, the test waits until PostgreSQL reports the second
    *blocked on a lock* — the state a statement is in while the row it collides
    with is invisible to it — and only then is the first commit released. Both
    writers are in flight at once, and which of them was waiting is read back
    from the database that made it wait.
    """
    user_id = uuid4()
    first_engine = create_engine(str(config.postgres_dsn))
    second_engine = create_engine(str(config.postgres_dsn))
    first_reached = asyncio.Event()
    release_first = asyncio.Event()
    first_held = _UncommittedSession(first_engine, reached=first_reached, release=release_first)

    try:
        async with first_held as first, create_session_factory(second_engine)() as second:
            second_pid = await second.scalar(text("SELECT pg_backend_pid()"))
            register_first = asyncio.create_task(register(first, user_id, FOUR_FIFTHS))
            await asyncio.wait_for(first_reached.wait(), timeout=_RACE_TIMEOUT)
            register_second = asyncio.create_task(
                register(second, user_id, THREE_FIFTHS, preprocessing_version="2.0")
            )
            await _await_waiting_on_a_lock(session, second_pid)
            release_first.set()
            await asyncio.gather(register_first, register_second)
    finally:
        await first_engine.dispose()
        await second_engine.dispose()

    rows = (
        await session.execute(
            select(UserFaceEmbedding.embedding, UserFaceEmbedding.preprocessing_version).where(
                UserFaceEmbedding.user_id == user_id
            )
        )
    ).all()
    assert len(rows) == 1
    assert rows[0].embedding[:2] == pytest.approx([3.0, 4.0])  # the second writer's vector
    assert rows[0].preprocessing_version == "2.0"  # and its identity, not a mixture
    assert await session.scalar(select(func.count()).select_from(UserFaceEmbedding)) == 1


# ── replace_event_faces ───────────────────────────────────────────────────────


async def test_replace_event_faces_stores_one_row_per_face(session: AsyncSession) -> None:
    """Two faces in, two rows out, each carrying the values nothing passed.

    The ids are distinct because the column's default is invoked once per row of
    a multi-row insert — one value shared between the rows would collide on the
    primary key — and ``created_at`` is set because the column's server default
    filled it. Neither value is in the writer's statement, which is what leaves
    both defaults exercised.
    """
    event_id, photo_id = str(uuid4()), str(uuid4())

    await store_faces(session, photo_id, [IDENTICAL, ORTHOGONAL], event_id=event_id)

    rows = await stored_faces(session, photo_id)
    assert len(rows) == 2
    assert {row.event_id for row in rows} == {event_id}
    assert {row.model_name for row in rows} == {MODEL_NAME}
    assert {row.model_version for row in rows} == {MODEL_VERSION}
    assert {row.preprocessing_version for row in rows} == {PREPROCESSING_VERSION}
    assert len({row.id for row in rows}) == 2
    assert all(row.created_at is not None for row in rows)
    # The two vectors that were handed in, and not a mixture of them.
    assert sorted(row.embedding[0] for row in rows) == pytest.approx([0.0, 1.0])


async def test_a_second_call_replaces_the_photos_rows(session: AsyncSession) -> None:
    """The replacement is wholesale: the first write's rows are gone, not added to.

    Asserted on the ids rather than on the count alone, because a writer that
    inserted the second set without deleting the first is caught by the count —
    while one that deleted the wrong rows is caught by nothing else.
    """
    photo_id = str(uuid4())
    await store_faces(session, photo_id, [IDENTICAL, ORTHOGONAL])
    replaced = await stored_faces(session, photo_id)

    await store_faces(session, photo_id, [FOUR_FIFTHS, THREE_FIFTHS, OPPOSITE])

    rows = await stored_faces(session, photo_id)
    assert len(rows) == 3
    assert not {row.id for row in rows} & {row.id for row in replaced}
    assert sorted(row.embedding[0] for row in rows) == pytest.approx([-3.0, 3.0, 4.0])


async def test_another_photos_rows_are_left_alone(session: AsyncSession) -> None:
    """The delete is scoped to the photograph being written.

    A replacement missing its ``WHERE`` is not a smaller result — it is every
    face the service has ever stored, replaced by one photograph's — so this
    states the half the count cannot: the other photograph's rows are still the
    ones it had.
    """
    ours, theirs = str(uuid4()), str(uuid4())
    await store_faces(session, theirs, [IDENTICAL])
    untouched = await stored_faces(session, theirs)

    await store_faces(session, ours, [ORTHOGONAL])

    kept = await stored_faces(session, theirs)
    assert [row.id for row in kept] == [row.id for row in untouched]
    assert len(await stored_faces(session, ours)) == 1


async def test_a_repeated_call_leaves_the_photo_with_the_same_rows(session: AsyncSession) -> None:
    """A redelivered job's second write is the same state, not a second copy.

    The rows are rewritten rather than recognised — the delete takes the first
    set and the insert writes the same vectors again — so what is idempotent is
    the state a reader sees: the same count, the same vectors, the same
    identity. The surrogate ids are not preserved and nothing asks them to be:
    no part of this service carries a row's id anywhere.
    """
    photo_id, event_id = str(uuid4()), str(uuid4())
    embeddings = [IDENTICAL, ORTHOGONAL]
    await store_faces(session, photo_id, embeddings, event_id=event_id)
    first = await stored_faces(session, photo_id)

    await store_faces(session, photo_id, embeddings, event_id=event_id)

    rows = await stored_faces(session, photo_id)
    assert len(rows) == len(first) == 2
    assert sorted(row.embedding[0] for row in rows) == pytest.approx(
        sorted(row.embedding[0] for row in first)
    )
    assert {row.event_id for row in rows} == {event_id}


async def test_a_refused_face_leaves_the_photos_earlier_rows(
    session: AsyncSession, engine: AsyncEngine
) -> None:
    """A write that cannot be inserted does not take the rows it was replacing with it.

    The delete and the insert are one transaction ending in one commit, and this
    is the test that says so: one embedding of the wrong width is refused by the
    column's own ``vector(128)``, and the state another session sees is the
    photograph's previous rows — same count, same ids — because nothing was
    committed. Without that placement the delete would have landed first, and a
    failed write on a redelivered job would have destroyed the faces the
    photograph had. Nothing afterwards recovers those: a face no longer stored
    is a face no later registration can be matched against.

    Read from a session of its own, because the aborted transaction is this
    one's — the rows asserted on are the committed ones, which is what the next
    delivery, and the scan for a late registration, would find.
    """
    photo_id = str(uuid4())
    await store_faces(session, photo_id, [IDENTICAL, ORTHOGONAL])
    stored = await stored_faces(session, photo_id)

    with pytest.raises(DataError, match=r"128 dimensions"):
        await store_faces(session, photo_id, [IDENTICAL, [0.5] * (EMBEDDING_DIM - 1)])

    async with create_session_factory(engine)() as other:
        rows = await stored_faces(other, photo_id)
    assert len(rows) == 2
    assert {row.id for row in rows} == {row.id for row in stored}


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


# ── nearest_event_faces ───────────────────────────────────────────────────────


async def test_nearest_event_faces_orders_by_ascending_cosine_distance(
    session: AsyncSession,
) -> None:
    """Four faces in four events, inserted farthest-first so the order is the distance's.

    The distances are the exact fractions the module's constants were chosen for
    — ``1 - 1``, ``1 - 4/5``, ``1 - 3/5`` and ``1 - (-3/5)`` — worked out by hand
    rather than read back out of the query the probe runs. Each face carries the
    event and the photograph it was found in, and the four are in four different
    events, so what comes back is one answer spanning events rather than one
    event's answer.
    """
    at = {
        "opposite": (str(uuid4()), str(uuid4())),
        "three_fifths": (str(uuid4()), str(uuid4())),
        "four_fifths": (str(uuid4()), str(uuid4())),
        "identical": (str(uuid4()), str(uuid4())),
    }
    for name, embedding in (
        ("opposite", OPPOSITE),
        ("three_fifths", THREE_FIFTHS),
        ("four_fifths", FOUR_FIFTHS),
        ("identical", IDENTICAL),
    ):
        event_id, photo_id = at[name]
        await store_faces(session, photo_id, [embedding], event_id=event_id)

    found = await scan(session)

    assert found == [
        (*at["identical"], pytest.approx(0.0)),
        (*at["four_fifths"], pytest.approx(0.2)),
        (*at["three_fifths"], pytest.approx(0.4)),
        (*at["opposite"], pytest.approx(1.6)),
    ]


async def test_rows_of_another_identity_triple_are_not_candidates(session: AsyncSession) -> None:
    """A face from another pipeline is never ranked, and an empty answer is not an error.

    A model change replaces the encoder and a preprocessing change moves the
    vectors, so a row stored under any other triple — here one under another
    ``model_name``, one under another ``model_version`` and one under another
    ``preprocessing_version`` — is not comparable with the query and is not a
    candidate. Each impostor is the vector *closest* to the query, at distance
    zero, so a filter missing any one of the three conjuncts would return it
    rather than merely leave it out.

    The table is populated and the answer is empty, which is the one thing this
    probe does differently from ``nearest_users``: that function raises
    ``IncompatibleVectorError`` for this shape, because for it a populated table
    with no comparable row means the stored vectors are unusable. A user who
    appears in no stored photograph is not an error, so the scan has to be able
    to say so with an empty list.
    """
    await store_faces(session, str(uuid4()), [IDENTICAL], model_name="some_other_model")
    await store_faces(session, str(uuid4()), [IDENTICAL], model_version="2.0")
    await store_faces(session, str(uuid4()), [IDENTICAL], preprocessing_version="2.0")

    assert await scan(session) == []


async def test_k_bounds_the_number_of_faces(session: AsyncSession) -> None:
    """``k`` cuts the answer at the far end, so what is left out is the farthest rows.

    The cap is a window over the ordering rather than an arbitrary subset, which
    is what makes a small ``k`` a smaller answer instead of a different one: with
    ``k=2`` the two nearest faces come back and the two farther ones are the ones
    left out. The four are stored farthest-first, so the pair that comes back is
    not the pair that was written first.
    """
    nearest, second, third, farthest = (str(uuid4()) for _ in range(4))
    for photo_id, embedding in (
        (farthest, OPPOSITE),
        (third, THREE_FIFTHS),
        (second, FOUR_FIFTHS),
        (nearest, IDENTICAL),
    ):
        await store_faces(session, photo_id, [embedding])

    found = await scan(session, k=2)

    assert [photo_id for _, photo_id, _ in found] == [nearest, second]


async def test_an_empty_table_returns_no_faces(session: AsyncSession) -> None:
    """Nothing has been stored yet — a valid empty answer, never an error."""
    assert await scan(session) == []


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
