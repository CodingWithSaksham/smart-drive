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

``registered_user`` is the other kind of question about that table: not "who
resembles this" but "who is this". It hands back the named user's row — the
vector and the identity triple that produced it — because a scan for a
registration that arrived after an event needs both, and ``None`` when nobody is
registered under the id, which is an answer rather than a failure.

``replace_event_faces`` is the module's other writer of a vector, and it writes
the ones no index holds: one row per face detected in an event photograph, kept
so a user who registers after the event is matched against photographs the
pipeline has already processed and forgotten. A photograph's rows are replaced
wholesale — deleted and re-inserted in one transaction with one commit — because
a redelivered job re-detects the same photograph rather than recognising its
faces, and because a failed insert has to leave the rows the photograph had.

``nearest_event_faces`` reads those rows back: the ``k`` faces nearest a newly
registered user's embedding, each with the event and photograph it was found in,
nearest first. It narrows by the identity triple and by nothing else — the
tolerance is the caller's, applied in Python, and the caller wants every event at
once — and its ``k`` is the caller's window on the ordering rather than a cap on
the answer. An empty result is a legitimate one, meaning a user in no stored
photograph: that is why this reader returns an empty list where ``nearest_users``
raises, and the difference is deliberate.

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

from sqlalchemy import Interval, cast, delete, exists, func, literal, select, update
from sqlalchemy.dialects.postgresql import insert

from database.models import EventFace, JobStatus, ProcessedJob, UserFaceEmbedding

# ``hnsw.ef_search`` is the number of candidates pgvector's HNSW walk fills before
# it returns anything, and it is therefore the largest number of rows an index
# scan yields whatever the ``LIMIT`` says — 40 by default, up to this maximum,
# which pgvector validates and errors outside of (1..1000).
_EF_SEARCH_MAX = 1000

# The floor under ``hnsw.max_scan_tuples``, which is pgvector's own default for
# it rather than a number of this module's choosing. The setting bounds how many
# tuples an iterative walk may visit, and the window alone is the wrong bound for
# it: the walk visits rows the identity filter then discards, so it has to see
# more tuples than the rows it returns, and a budget of the window is *smaller*
# than the default for every window under this one. See
# :func:`nearest_event_faces` for the measurement.
_SCAN_TUPLES_FLOOR = 20_000

# The multiple of ``work_mem`` an HNSW walk may retain before it stops, at the
# maximum pgvector accepts (1..1000). It is a ceiling on the scan's own memory
# and not an allocation — what a walk holds follows the tuples it actually
# visits, which ``hnsw.max_scan_tuples`` bounds — and the maximum is what keeps
# the memory half of the budget from ending a walk below the tuple half, a stop
# neither the caller nor the query can see. See :func:`nearest_event_faces`.
_SCAN_MEM_MULTIPLIER = 1000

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


async def replace_event_faces(
    session: AsyncSession,
    *,
    event_id: str,
    photo_id: str,
    embeddings: Sequence[Sequence[float] | NDArray[np.floating]],
    model_name: str,
    model_version: str,
    preprocessing_version: str,
) -> None:
    """Store ``embeddings`` as ``photo_id``'s faces, replacing whatever was there.

    One row per face, and **every** face the caller detected rather than only the
    ones that matched a registered user. A face left out because it already
    matched somebody is invisible to a second user it also resembles, and nothing
    afterwards recovers it: the job holds the only evidence the face was ever
    there, and the job then drops it.

    The photograph's rows are deleted first and the given ones inserted after,
    with **one commit at the end** — and that single commit is what makes the
    delete safe rather than destructive. An insert the database refuses leaves
    the transaction aborted, so the delete goes with it: the photograph keeps the
    rows it had, and the caller's own failure handling rolls the session back. A
    delete committed on its own would instead turn one refused vector into a
    photograph with no faces at all, and that is evidence no redelivery can
    reconstruct — the job would have to fetch and re-detect the original bytes.

    Delete-first rather than inserting and then removing the rows that are no
    longer there: the second shape has to read the new ids back (``RETURNING
    id``) to tell them from the old ones, and it buys no atomicity this does not
    already have. There is no ``session.begin()`` either: these are statements in
    whatever transaction the session already holds, and this module's rule is
    statements followed by one commit (see the module docstring). At the one call
    site, ``claim_job`` has just committed, so nothing else is pending.

    Zero embeddings is legitimate and means the photograph has no faces: its rows
    are deleted and nothing is inserted. That is what "no faces" has to mean once
    a photograph's vectors are remembered, and it is also how a redelivered job
    whose detector now finds none leaves the table as its own run describes it.

    ``id`` and ``created_at`` are deliberately not written: the column's
    Python-side default and its server default supply them, so a caller has no
    value to invent for either. The identity triple is recorded on every row for
    the reason ``upsert_embedding`` records it — a vector is only comparable
    within one such triple — and here it is also the filter a later scan for a
    new user runs under.

    The write is committed before returning, like every other write in this
    module: a pipeline that goes on to publish is one whose faces are already
    durable.
    """
    await session.execute(delete(EventFace).where(EventFace.photo_id == photo_id))
    if embeddings:
        # One statement for the photograph's faces, so a photo with twenty of
        # them is one round trip. The column default is applied per row, which
        # is what gives each row its own id.
        await session.execute(
            insert(EventFace).values(
                [
                    {
                        "event_id": event_id,
                        "photo_id": photo_id,
                        "embedding": embedding,
                        "model_name": model_name,
                        "model_version": model_version,
                        "preprocessing_version": preprocessing_version,
                    }
                    for embedding in embeddings
                ]
            )
        )
    await session.commit()


async def registered_user(session: AsyncSession, user_id: UUID) -> UserFaceEmbedding | None:
    """``user_id``'s registration row, or ``None`` if nobody is registered under it.

    The read a scan for a late registration starts with, and it hands back the
    whole row rather than only its vector for :func:`existing_job`'s reason: the
    caller has two questions and not one. The vector is what the scan compares
    against the stored event faces, and the identity triple beside it is what
    says those comparisons *mean* something — a vector is only comparable with
    one from the same pipeline, and a scan that ranked across two would return
    numbers rather than distances. Nothing is persisted and nothing is committed:
    this is a read.

    ``None`` is an answer rather than a failure — a registration can be replaced
    or removed between the API writing a scan request and the worker reading it —
    and what such a request deserves is the caller's decision. Nor does a table
    full of other identities make this an
    :class:`IncompatibleVectorError`, unlike :func:`nearest_users`: that function
    refuses because an empty gallery and an incompatible one must not look alike
    to a *match*, while this one answers about a single named user and knows which
    of the two it is looking at.
    """
    return await session.scalar(
        select(UserFaceEmbedding).where(UserFaceEmbedding.user_id == user_id)
    )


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


async def nearest_event_faces(
    session: AsyncSession,
    embedding: Sequence[float] | NDArray[np.floating],
    *,
    model_name: str,
    model_version: str,
    preprocessing_version: str,
    k: int,
) -> list[tuple[str, str, float]]:
    """The stored faces nearest to ``embedding``, as ``(event_id, photo_id, distance)``.

    The probe the retroactive scan is built on: one top-``k`` query over the faces
    ``replace_event_faces`` stored, nearest first, so a user who registers after an
    event is matched against photographs the pipeline has already processed and
    forgotten. ``distance`` is cosine distance in ``[0, 2]``, computed by
    PostgreSQL, and only rows from the given ``model_name``, ``model_version`` and
    ``preprocessing_version`` are ranked — a vector is only comparable with one
    from the same pipeline, so another triple's rows are not candidates.

    **``k`` is the caller's and it grows.** It is a window on the ordering rather
    than a result cap, and that is the one rule that matters here: rows arrive
    sorted by distance, so what a fixed cap would cut correlates with event,
    lighting and camera, and a user could lose every photograph of one event while
    the result still read as a complete success — systematic truncation, not
    merely a smaller answer. A caller that grows ``k`` until the table is
    exhausted or everything inside its tolerance is in hand degrades to
    approximation instead, which is the failure a product can accept. The
    ``ORDER BY`` carries the query's other half for the same reason it carries
    this one: pgvector's HNSW index serves top-``k`` queries only, so it is the
    ordering that keeps the statement index-eligible.

    **The walk's own budget is raised to the window, and that is not optional.**
    pgvector's HNSW scan fills a candidate queue of ``hnsw.ef_search`` rows and
    returns at most that many whatever the ``LIMIT`` says — 40 by default — so a
    caller asking for 1000 rows would be handed 40 and would read the short window
    as a table with nothing more in it. Measured on a 1,000-row fixture with the
    sequential scan disabled: 40 rows at the default, 1000 with this function's
    own settings. So the probe sets ``hnsw.ef_search`` to the window asked for —
    clamped to ``_EF_SEARCH_MAX``, the largest value pgvector accepts — and sets
    ``hnsw.iterative_scan`` to ``strict_order``, which is what lets a window wider
    than that maximum keep filling, in distance order, which the ordering here and
    any caller's reading of ``rows[-1]`` depend on.

    **Two further budgets bound that same walk, and both are raised here.** An
    iterative scan stops when it has visited ``hnsw.max_scan_tuples`` tuples
    (20,000 by default) *or* when the memory it has retained — the visited rows
    and the candidates still to explore — passes ``work_mem`` times
    ``hnsw.scan_mem_multiplier`` (4 MB times 1 by default). Either one ends the walk
    with fewer rows than the window asked for, and a short window is read by the
    caller as a table with nothing more in it, so the budget is not a tuning
    knob: it is the difference between a window and a silently truncated answer.
    Measured with the sequential scan disabled and the probe's ``ef_search`` and
    ``iterative_scan`` in place, a 25,000-row window on a 30,000-row table came
    back with 20,214 rows at the defaults and with all 25,000 once
    ``max_scan_tuples`` was raised — the tuple cap was the stop; a 64,000-row
    window on a 120,000-row table came back with 24,118 rows even with
    ``max_scan_tuples`` at 500,000, and with all 64,000 once the memory budget
    was raised too — there the memory cap was the stop, at the same
    ``max_scan_tuples``. Which half binds first depends on how much of a walk is
    retained rather than returned, so both are raised:
    ``hnsw.max_scan_tuples`` to the window, never below ``_SCAN_TUPLES_FLOOR`` —
    a window of its own size is enough when nothing is filtered out, and the
    floor is what keeps the default's headroom for the case that filters: on a
    table holding two identities, a 1,000-row window over the *farther* one
    filled with a 20,000-tuple budget and returned **no rows at all** with
    1,000; and ``hnsw.scan_mem_multiplier`` to ``_SCAN_MEM_MULTIPLIER``, so the
    memory half of the budget cannot end a walk below the tuple half.

    All four settings are set ``is_local``, so they last no longer than the
    transaction the probe runs in rather than following the session. The memory
    budget is raised through ``hnsw.scan_mem_multiplier`` and not through
    ``work_mem`` for that same reason: ``work_mem`` is transaction-wide, so
    raising it here would quietly change the plan of every other statement that
    transaction runs, while the multiplier reaches this scan alone.

    Nothing here is filtered by distance: the tolerance belongs to the caller,
    who compares it in Python against the distances returned — a range predicate
    (``embedding <=> :query <= tolerance``) plans as a Seq Scan, and no setting
    changes that (``docs/retroactive-matching.md`` §2). Nor is anything filtered
    by ``event_id``: the caller wants every event at once and groups the result
    downstream, so asking for one album at a time would buy nothing and lose the
    faces of the events the user had forgotten (§3).

    An empty answer is a legitimate result — a registered user who appears in no
    photograph — so, unlike :func:`nearest_users`, a populated table with no
    comparable row is not :class:`IncompatibleVectorError`. This is a read, and
    commits nothing.
    """
    # The walk's budget, set before the query and scoped to this transaction.
    await session.execute(
        select(
            func.set_config("hnsw.ef_search", str(min(max(k, 1), _EF_SEARCH_MAX)), True),
            func.set_config("hnsw.iterative_scan", "strict_order", True),
            func.set_config("hnsw.max_scan_tuples", str(max(k, _SCAN_TUPLES_FLOOR)), True),
            func.set_config("hnsw.scan_mem_multiplier", str(_SCAN_MEM_MULTIPLIER), True),
        )
    )
    distance = EventFace.embedding.cosine_distance(embedding)
    statement = (
        select(EventFace.event_id, EventFace.photo_id, distance.label("distance"))
        .where(
            EventFace.model_name == model_name,
            EventFace.model_version == model_version,
            EventFace.preprocessing_version == preprocessing_version,
        )
        .order_by(distance)
        .limit(k)
    )
    rows = (await session.execute(statement)).all()
    return [(row.event_id, row.photo_id, row.distance) for row in rows]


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
