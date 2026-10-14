"""The embedding index, and the ledger of jobs the worker has taken.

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

The rest of the module is the queue consumer's ledger, over ``processed_jobs``:
``claim_job`` takes a job key or reports that someone else holds it,
``existing_job`` reads the row one already has — its state and the two
identities a reused key is told apart from a duplicate by — and
``mark_job_completed`` / ``mark_job_failed`` write the terminal state. The claim is the one that has to be
atomic — a duplicate delivery must not start a second run of a job already in
flight — so it is a single ``ON CONFLICT DO UPDATE`` with its condition in the
statement, the same shape as the registration above. A row that has been
``processing`` for longer than the window it is handed is presumed abandoned:
the caller passes the worker's own visibility timeout, which is the deployment's
statement of how long a job may take, so a claim older than that belongs to a
worker SQS has already stopped waiting for.

Nothing here is generic: a handful of operations over two tables, no base class,
no unit-of-work beyond each write's own commit.
"""

from __future__ import annotations

from datetime import timedelta
from typing import TYPE_CHECKING

from sqlalchemy import Interval, cast, exists, func, literal, select, update
from sqlalchemy.dialects.postgresql import insert

from database.models import JobStatus, ProcessedJob, UserFaceEmbedding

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


async def claim_job(
    session: AsyncSession,
    job_key: str,
    event_id: str,
    photo_id: str,
    *,
    stale_after_seconds: float,
) -> bool:
    """Take the claim on ``job_key``, or report that it is not this caller's to take.

    ``True`` means this caller now owns the job: either no row existed, or the
    row was ``processing`` and older than ``stale_after_seconds`` — a claim that
    outlived the window SQS waits for, which the caller fills with the worker's
    own visibility timeout. ``False`` means the row is terminal (the job is done)
    or ``processing`` and recent (someone else is on it), and the caller must
    not do the work.

    The condition rides in the statement rather than being read and then acted
    on: two deliveries arriving together both run this one upsert, and the row
    lock decides between them, so they cannot both be answered ``True``. Both
    sides of the staleness comparison are PostgreSQL's clock — ``now()`` against
    ``received_at``, which defaults to it — so a worker whose clock disagrees
    with the database's cannot declare a fresh claim abandoned.

    The write is committed before returning, like the registration above: the
    claim is what keeps a second delivery off the job, so it has to be visible to
    the worker that owns that delivery.
    """
    statement = (
        insert(ProcessedJob)
        .values(
            job_key=job_key,
            event_id=event_id,
            photo_id=photo_id,
            status=JobStatus.PROCESSING,
        )
        .on_conflict_do_update(
            index_elements=[ProcessedJob.job_key],
            set_={
                "event_id": event_id,
                "photo_id": photo_id,
                "status": JobStatus.PROCESSING,
                "result_id": None,
                "received_at": func.now(),
                "completed_at": None,
            },
            where=(
                (ProcessedJob.status == JobStatus.PROCESSING)
                & (
                    ProcessedJob.received_at
                    <= func.now() - cast(literal(timedelta(seconds=stale_after_seconds)), Interval)
                )
            ),
        )
        .returning(ProcessedJob.job_key)
    )
    claimed = await session.scalar(statement)
    await session.commit()
    return claimed is not None


async def existing_job(session: AsyncSession, job_key: str) -> ProcessedJob | None:
    """The job already recorded under ``job_key``, or ``None`` if the ledger has none.

    The row rather than its status, because a delivery that finds one has two
    questions and not one: what became of the job — ``processing`` is in flight,
    ``completed`` and ``failed`` are terminal, and a result has been published
    for both — and *which* job it was. The key is the producer's, so a second
    photo can arrive under a key the first already used, and ``event_id`` and
    ``photo_id`` are what tell a reused key from a duplicate delivery of the
    same job. Only the caller knows what to do about the difference.
    """
    return await session.scalar(select(ProcessedJob).where(ProcessedJob.job_key == job_key))


async def mark_job_completed(session: AsyncSession, job_key: str, *, result_id: str | None) -> None:
    """Record ``job_key`` as finished and successful.

    ``result_id`` is the SQS message id of the result that was published for it —
    the receipt that says Events has been told, which is what makes a later
    delivery of the same job an acknowledgement rather than a second run. It is
    nullable because a queue that answers without a message id is a fact about
    the response, not a reason to lose the job.
    """
    await _finish_job(session, job_key, status=JobStatus.COMPLETED, result_id=result_id)


async def mark_job_failed(session: AsyncSession, job_key: str, *, result_id: str | None) -> None:
    """Record ``job_key`` as finished and failed, with the result that reported it.

    Terminal for the same reason ``completed`` is: the failure's code has been
    published, so a redelivery has nothing left to do. It is not a retry state —
    a job that is going to be retried keeps its ``processing`` row.
    """
    await _finish_job(session, job_key, status=JobStatus.FAILED, result_id=result_id)


async def _finish_job(
    session: AsyncSession, job_key: str, *, status: JobStatus, result_id: str | None
) -> None:
    """Write a terminal state, committed before returning.

    One statement and one commit, so a worker that reports a job as finished has
    the row durable rather than pending — the same rule the registration follows.
    There is deliberately no function here that writes ``processing``: that state
    is only ever the result of a claim, which is what carries the staleness rule.

    The write only lands while the row is still ``processing``, which is what
    keeps two workers from contradicting each other about one job. A job whose
    pipeline outlives the visibility window is claimed a second time — that is
    what the window is for — so both workers can reach this statement, and a
    result has been published by both by the time either gets here. An
    unconditional update would keep whichever landed last, so the ledger could
    end up holding ``failed`` for a job another worker's ``completed`` was
    published for, and a redelivery would be judged against a state that
    contradicts what Events was told. Fenced, the first terminal write wins:
    the row is terminal from then on, and the second worker's write is refused.

    A refused write is not a failure to report. It means the row is already
    terminal — someone has published a result for this job — so the caller's
    message is still a delivery whose work is done, and acknowledging it stays
    right. Nothing here returns how many rows were written: the rule is "the
    row is terminal when this returns", and that holds either way.
    """
    await session.execute(
        update(ProcessedJob)
        .where(ProcessedJob.job_key == job_key, ProcessedJob.status == JobStatus.PROCESSING)
        .values(status=status, result_id=result_id, completed_at=func.now())
    )
    await session.commit()
