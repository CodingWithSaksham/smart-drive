"""The embedding index: the one write a registration makes and the one read a match makes.

``upsert_embedding`` keeps one row per user, ever. The primary key is the rule
and ``ON CONFLICT DO UPDATE`` applies it inside a single statement, so a second
registration replaces the first rather than duplicating it, and two concurrent
registrations cannot both insert.

``nearest_users`` answers the matcher's question for one face: the ``k`` users
closest to it, nearest first, each with a cosine distance and never with a
vector. Only rows from the same ``model_name``, ``model_version`` **and**
``preprocessing_version`` are comparable and so are candidates — what produced
the vector is the triple, and a preprocessing change moves the vectors as surely
as a model change does. When the table holds embeddings but none for the
requested triple, that is :class:`IncompatibleVectorError` rather than an empty
answer — "the data is incompatible" and "nobody has registered yet" must not be
the same event.

Nothing here is generic: two operations over one table, no base class, no
unit-of-work beyond the write's own commit.
"""

from __future__ import annotations

from typing import TYPE_CHECKING

from sqlalchemy import exists, func, select
from sqlalchemy.dialects.postgresql import insert

from database.models import UserFaceEmbedding

if TYPE_CHECKING:
    from collections.abc import Sequence
    from uuid import UUID

    import numpy as np
    from numpy.typing import NDArray
    from sqlalchemy.ext.asyncio import AsyncSession


class IncompatibleVectorError(Exception):
    """Embeddings are stored, but none from the requested model and version.

    Distinct from an empty match list, which means no rows exist at all. This
    one says the stored vectors came from a different encoding — distances
    against them would be numbers that mean nothing — so the caller must fail
    the search rather than report an empty one.
    """


async def upsert_embedding(
    session: AsyncSession,
    user_id: UUID,
    embedding: Sequence[float] | NDArray[np.floating],
    *,
    model_name: str,
    model_version: str,
    preprocessing_version: str,
) -> None:
    """Store ``user_id``'s embedding, replacing whatever was stored before.

    ``embedding`` is 128 floats, as a sequence or a numpy array — the dlib
    encoder hands its encoding over as one; the column and its CHECK constraint
    refuse any other length. The identity columns are written on every
    registration, so they always describe the vector actually stored.

    The write is committed before returning: a caller that reports a successful
    registration has a durable row, not one waiting on a commit it does not own.
    """
    statement = insert(UserFaceEmbedding).values(
        user_id=user_id,
        embedding=embedding,
        model_name=model_name,
        model_version=model_version,
        preprocessing_version=preprocessing_version,
    )
    await session.execute(
        statement.on_conflict_do_update(
            index_elements=[UserFaceEmbedding.user_id],
            set_={
                "embedding": statement.excluded.embedding,
                "model_name": statement.excluded.model_name,
                "model_version": statement.excluded.model_version,
                "preprocessing_version": statement.excluded.preprocessing_version,
                "updated_at": func.now(),
            },
        )
    )
    await session.commit()


async def nearest_users(
    session: AsyncSession,
    embedding: Sequence[float] | NDArray[np.floating],
    *,
    model_name: str,
    model_version: str,
    preprocessing_version: str,
    k: int,
    max_distance: float,
) -> list[tuple[UUID, float]]:
    """The users nearest to ``embedding``, as ``(user_id, distance)``, nearest first.

    ``distance`` is cosine distance in ``[0, 2]``, computed by PostgreSQL over
    the HNSW index; only rows produced by the given ``model_name``,
    ``model_version`` and ``preprocessing_version`` are considered, so a vector
    is never ranked against one that a different pipeline produced. Rows farther
    than ``max_distance`` are dropped, so the result may hold fewer than ``k``
    entries or none — a valid answer, and the reason the vectors themselves are
    never selected.

    Raises :class:`IncompatibleVectorError` when rows exist but none match the
    requested identity.
    """
    distance = UserFaceEmbedding.embedding.cosine_distance(embedding)
    statement = (
        select(UserFaceEmbedding.user_id, distance.label("distance"))
        .where(
            UserFaceEmbedding.model_name == model_name,
            UserFaceEmbedding.model_version == model_version,
            UserFaceEmbedding.preprocessing_version == preprocessing_version,
        )
        .order_by(distance)
        .limit(k)
    )
    rows = (await session.execute(statement)).all()

    # Nothing matched the identity triple. That is only "no data yet" if the
    # table is empty; a populated table means the stored embeddings are
    # incompatible.
    if not rows and await session.scalar(select(exists().select_from(UserFaceEmbedding))):
        raise IncompatibleVectorError(
            f"no stored embeddings for model_name={model_name!r} "
            f"model_version={model_version!r} "
            f"preprocessing_version={preprocessing_version!r}"
        )

    return [(row.user_id, row.distance) for row in rows if row.distance <= max_distance]
