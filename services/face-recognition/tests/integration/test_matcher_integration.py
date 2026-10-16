"""``match_faces`` against a live PostgreSQL with pgvector.

The database is real because most of what this stage does is the database's:
which rows the identity triple admits, the order cosine distance puts them in,
and the distance the stage reports are all decided in SQL, and a stub that
answered them would be answering its own question. What is left for this stage
is the part worth pinning here — that every user inside the tolerance comes
back rather than only the nearest one, that a photo's faces collapse to one
entry per user at that user's smallest distance, and that the collapsed order
does not depend on the order the faces arrived in.

**The identity comes from one object, and that is the whole design.** An
earlier version of this module wrote rows under the literal ``"1.0"`` while
``match_faces`` asked for ``Config.recorded_preprocessing_version``, which
composes ``"1.0+det=hog+jit=1"``. Each half is correct alone and the pair is
not, so ``nearest_users`` found a populated table whose rows belonged to no
identity it knew and raised ``IncompatibleVectorError`` — on rows this module
had written itself. Nine of its eleven scenarios failed; the two that passed
were the empty gallery, which has no row to admit, and the one that expected a
refusal anyway. The :func:`settings` fixture is what makes the mistake
unrepresentable, because the row's identity and the query's identity are fields
of one object and cannot be written separately.

``tests/conftest.py`` pins ``POSTGRES_DSN`` to the pgvector service in
``docker-compose.test.yml`` and pins no ``FACE_*`` setting, so the identity here
is the service's own defaults — and the module still passes under an exported
``FACE_DETECTION_MODEL`` or ``NUM_JITTERS``, because both sides move together.
"""

from __future__ import annotations

import math
import re
from typing import TYPE_CHECKING
from uuid import UUID, uuid4

import numpy as np
import pytest
from conftest import build_schema_from_scratch
from sqlalchemy import text

from config import Config, config
from database.repositories import IncompatibleVectorError, upsert_embedding
from database.session import create_engine, create_session_factory
from indexer.inference import DetectedFace
from indexer.matching import match_faces

if TYPE_CHECKING:
    from collections.abc import AsyncIterator, Sequence

    from sqlalchemy.ext.asyncio import AsyncEngine, AsyncSession

pytestmark = pytest.mark.integration

EMBEDDING_DIM = 128

# The tolerance these scenarios are stated against. Declared here rather than
# read back out of ``conftest`` for the reason ``test_repositories.py`` passes
# its own: a module that inherits the number cannot tell when the number moves.
_MAX_DISTANCE = 0.6


def _unit_vector_at(cosine_distance: float, *, plane: int = 0) -> list[float]:
    """A unit vector at exactly ``cosine_distance`` from the unit vector of ``plane``.

    ``cos = 1 - distance``, and the second component is the sine that makes the
    norm 1, so the distance is the value asked for rather than something near
    it. ``plane`` picks which pair of axes the rotation happens in, which is how
    a scenario below gets two vectors that are orthogonal to each other.
    """
    cosine = 1.0 - cosine_distance
    sine = math.sqrt(max(0.0, 1.0 - cosine * cosine))
    vector = [0.0] * EMBEDDING_DIM
    vector[2 * plane] = cosine
    vector[2 * plane + 1] = sine
    return vector


def _face_at_origin() -> DetectedFace:
    """A detected face whose embedding is the first axis: ``[1, 0, …, 0]``."""
    vector = np.zeros(EMBEDDING_DIM, dtype=np.float32)
    vector[0] = 1.0
    return DetectedFace(embedding=vector)


def _face_from_vector(components: Sequence[float]) -> DetectedFace:
    """A detected face whose embedding is ``components``, as the engine would hand one on."""
    return DetectedFace(embedding=np.asarray(components, dtype=np.float32))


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


@pytest.fixture
def settings() -> Config:
    """The settings the rows and the query are both written under.

    This is the fix, not a convenience. The identity triple a row carries and
    the triple ``match_faces`` asks for are read from these same fields, so the
    two cannot be written separately and drift — which is exactly how the first
    version of this module failed, described in the module docstring.
    """
    return config.model_copy(update={"match_max_distance": _MAX_DISTANCE})


async def _register(
    session: AsyncSession,
    user_id: UUID,
    cosine_distance: float,
    *,
    settings: Config,
    plane: int = 0,
    preprocessing_version: str | None = None,
) -> None:
    """One registration, under ``settings``' identity unless a test varies it.

    ``preprocessing_version`` defaults to the derived one the matcher queries
    with, so only the test that is *about* an identity mismatch passes its own.
    """
    await upsert_embedding(
        session,
        user_id,
        _unit_vector_at(cosine_distance, plane=plane),
        model_name=settings.face_model_name,
        model_version=settings.face_model_version,
        preprocessing_version=(
            settings.recorded_preprocessing_version
            if preprocessing_version is None
            else preprocessing_version
        ),
    )


# ── What the query admits ─────────────────────────────────────────────────────


async def test_a_gallery_with_nobody_in_it_returns_no_matches(
    session: AsyncSession, settings: Config
) -> None:
    """No rows at all is an empty answer, not a failure — the index is merely new."""
    matches = await match_faces(session, [_face_at_origin()], settings=settings)

    assert matches == []


async def test_one_user_within_the_tolerance_is_matched_at_its_own_distance(
    session: AsyncSession, settings: Config
) -> None:
    """The distance that comes back is the database's own cosine distance."""
    alice = uuid4()
    await _register(session, alice, 0.040, settings=settings)

    matches = await match_faces(session, [_face_at_origin()], settings=settings)

    assert [match.user_id for match in matches] == [alice]
    assert matches[0].distance == pytest.approx(0.040, abs=1e-4)


async def test_a_user_past_the_tolerance_is_not_returned(
    session: AsyncSession, settings: Config
) -> None:
    """The cap is applied in SQL, so a user past it is not in the answer at all.

    Registered on the second axis, which is orthogonal to the query and so at
    cosine distance 1.0 — comfortably past the 0.6 these scenarios use.
    """
    stranger = uuid4()
    await _register(session, stranger, 1.0, settings=settings, plane=1)

    matches = await match_faces(session, [_face_at_origin()], settings=settings)

    assert matches == []


async def test_every_user_within_the_tolerance_is_returned_not_only_the_nearest(
    session: AsyncSession, settings: Config
) -> None:
    """Both users inside the cap are reported, nearest first.

    This is the invariant the module docstring states — "every user appearing
    once, at that user's smallest distance across the photo's faces" — and the
    one a margin gate would break: a gate that admitted only the nearest
    candidate would return ``[alice]`` here and pass every other scenario in
    this module. A face whose two nearest registered users are both inside the
    tolerance is two candidate matches, and nothing here is entitled to choose
    between them.
    """
    alice, bob = uuid4(), uuid4()
    await _register(session, alice, 0.040, settings=settings)
    await _register(session, bob, 0.060, settings=settings)

    matches = await match_faces(session, [_face_at_origin()], settings=settings)

    assert [match.user_id for match in matches] == [alice, bob]
    assert [match.distance for match in matches] == pytest.approx([0.040, 0.060], abs=1e-4)


# ── Collapsing a photo ────────────────────────────────────────────────────────


async def test_two_faces_matching_one_user_collapse_to_the_smaller_distance(
    session: AsyncSession, settings: Config
) -> None:
    """A user is one entry in the photo's result, at that user's best distance."""
    alice = uuid4()
    await _register(session, alice, 0.0, settings=settings)

    first = _face_from_vector(_unit_vector_at(0.045))
    second = _face_from_vector(_unit_vector_at(0.035))

    matches = await match_faces(session, [first, second], settings=settings)

    assert [match.user_id for match in matches] == [alice]
    assert matches[0].distance == pytest.approx(0.035, abs=1e-4)


async def test_equal_distances_are_ordered_by_user_id_whatever_order_the_faces_arrive_in(
    session: AsyncSession, settings: Config
) -> None:
    """Two users at the same distance still have one order, and it is not the input's.

    Each face is orthogonal to the other's user, so each face answers with one
    user at the same distance; ordering by distance alone would leave them in
    the order the faces reached the collapse, which is the dependence the
    ``(distance, user_id)`` key exists to remove. The faces are passed in the
    reverse of the expected answer for that reason.

    **The distance is 0.0 so that the tie is exact rather than merely close.**
    At any other separation the two users' vectors carry their non-zero
    components at different indices — 0 and 1 for one, 2 and 3 for the other —
    and pgvector reduces those during a vectorised dot product. Whether two such
    sums round to the same ``float4`` is then a property of the summation order,
    which is the build's and the CPU's to decide, not this test's. Measured
    under numpy the two distances are equal to the last bit, and the assertion
    below would still pass if they were not: the users are registered so the
    nearer one is also the lower id, so a distance ordering and an id ordering
    agree. That is the trap. At 0.0 every component is exactly representable,
    the dot product is exactly 1.0, and the tie holds on any hardware — so a
    failure here is the tie-break and nothing else.
    """
    first_user, second_user = UUID(int=1), UUID(int=2)
    await _register(session, first_user, 0.0, settings=settings, plane=0)
    await _register(session, second_user, 0.0, settings=settings, plane=1)

    # Both faces sit on an axis, so each resembles exactly one of the two users.
    face_on_first_axis = _face_at_origin()
    face_on_second_axis = _face_from_vector(_unit_vector_at(0.0, plane=1))

    matches = await match_faces(
        session, [face_on_second_axis, face_on_first_axis], settings=settings
    )

    assert [match.user_id for match in matches] == [first_user, second_user]
    assert [match.distance for match in matches] == [0.0, 0.0]


# ── The failure this stage does not author ────────────────────────────────────


async def test_a_row_written_under_another_identity_is_refused_rather_than_read_as_no_match(
    session: AsyncSession, settings: Config
) -> None:
    """A populated table of the wrong identity is an error, and it names the identity asked for.

    The mismatch is on ``preprocessing_version`` because that is the component
    ``Config.recorded_preprocessing_version`` composes from the detector and the
    jitter count — the two settings that move the encoding without moving the
    model name. This is the failure an earlier version of this module produced
    by accident, so it is the one the module now asserts on purpose.
    """
    alice = uuid4()
    await _register(
        session,
        alice,
        0.040,
        settings=settings,
        preprocessing_version=f"{settings.recorded_preprocessing_version}+autre",
    )

    with pytest.raises(
        IncompatibleVectorError, match=re.escape(settings.recorded_preprocessing_version)
    ):
        await match_faces(session, [_face_at_origin()], settings=settings)
