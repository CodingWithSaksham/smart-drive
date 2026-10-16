"""The scan that finds the photographs a user who registered after an event appears in.

A registration arrives after the event, and everything the pipeline knew about
that event's photographs was let go when their jobs finished. What survives is
the ``event_faces`` rows the job consumer wrote at ingest (``indexer/sqs.py``) —
one vector per face that was detected — and this stage is what turns them into
the photographs the new user appears in: one probe per window, nearest first,
until the answer is provably complete.

**The window grows, and it is never a result cap.** ``nearest_event_faces`` takes
a ``k`` and returns the ``k`` faces nearest the new embedding, and the rows
arrive sorted by distance — so a fixed ``k`` would cut the answer at a distance
that correlates with the event, its lighting and its camera. That is not a
smaller answer but a *systematic* one: a user could lose every photograph of one
event while the result still read as a complete success. So ``k`` starts at
``START_K`` and multiplies by ``GROWTH`` whenever the window it asked for came
back full of matches, and the loop stops only where it can prove nothing is
missing:

* **the window came back short** — fewer rows than ``k`` means the table has no
  more rows to give, so everything there is is in hand;
* **the k-th distance is past the tolerance** — the rows are ordered, so every
  row past this window is farther still, and everything the tolerance admits is
  inside the window already.

The first of those has a second cause the loop cannot see: pgvector's HNSW walk
stops when its own resource budget is spent, which looks exactly like an
exhausted table from here, so a short window whose farthest row is still inside
the tolerance is logged as a warning rather than returned quietly — the
measurements behind that, and why the exit itself is kept, are in
:func:`scan_faces`.

**Each window's rows are merged into the answer, not replaced by them.** The
photograph-to-distance map accumulates, because an HNSW top-``k`` is approximate
and not monotone in ``k``: a wider window can omit a row a narrower one returned,
and the exit condition is read from that wider window too — so an answer rebuilt
from the last window could drop a photograph the scan had already found while
still reporting itself complete. A union cannot invent a match either, because
every distance pgvector returns is exact and only the candidate set is
approximate.

The tolerance is applied here, in Python, to rows the database did not filter: a
range predicate on the embedding (``embedding <=> :query <= tolerance``) is
measured to plan as a Seq Scan on this table and no setting changes that
(``docs/retroactive-matching.md`` §2). The query is likewise not scoped by
``event_id``: every event is wanted at once and grouped downstream (§3), and
asking album by album would lose the events the user had forgotten. The walk's
own budgets are the probe's rather than this stage's: ``nearest_event_faces``
sets ``hnsw.ef_search``, ``hnsw.iterative_scan`` and the scan's two resource
settings, transaction-locally, for the window it is asked for, because a window
of ``k`` is otherwise filled to the walk's default budget rather than to ``k``
(``database/repositories.py`` measures both) — and this stage's reading of a
short window depends on that being true.

**The query is written as an indexed top-``k``, and nothing here asserts the
plan.** The ordering and the limit are the whole of what makes pgvector's HNSW
index usable — it serves top-``k`` queries and no range predicate (§2) — and the
tests that keep the shape honest are the probe's own: deleting the ordering or
the limit from ``nearest_event_faces`` fails its ordering and ``k`` cases in
``tests/integration/test_repositories.py``, measured when it was written. Which
plan the planner then picks *for* that shape is a cost decision about the table
in front of it rather than a property of this code, and it is not assertable
here: on the few-thousand-row fixture the integration suite builds, a Seq Scan
with a sort is genuinely the cheaper plan at every window this scan issues
(measured on 3,000 rows: an index scan at ``k`` = 5, 25 and 100, a seq scan with
a sort at ``k`` = 500 and above), while the regime where the index wins at the
windows the loop really asks for is the design note's 20,000-row measurement. A
plan assertion on the smaller fixture would certify a window the scan cannot
issue and would flip on a machine whose planner settings differ.

**A photograph is one entry, at its best distance.** The probe answers per face,
so a photograph with three faces that resemble the same user contributes three
rows for the same ``(event_id, photo_id)``. Collapsing them here — the way
``indexer/matching.py`` collapses a photograph's faces per user — is what makes
the answer one entry per photograph. Without it, whatever publishes these would
publish several presences for one photograph, and the distance each carried
would be whichever row arrived last rather than the best one, which is the value
the product ranks by.

**The ceiling is loud.** ``retroactive_max_probes`` bounds how far ``k`` may
grow, because a scan that runs for ever on one registration is a failure of its
own; when it binds, the scan returns what it holds *and logs a warning naming
it*, since a silent early exit is the same class of failure as a fixed ``LIMIT``
— an answer that is short and indistinguishable from a complete one. The bound
is a number of candidates rather than a time, so one user's answer cannot differ
from another's because of machine load, and it binds the window itself rather
than being checked after the fact: the first window is ``min(START_K, ceiling)``
and every growth is clamped to the ceiling, so no probe ever asks the database
for more than the configured number of candidates. It is also not a result cap:
it is only reachable when the window is full of matches, which is the case a scan
is supposed to serve.

The identity triple comes from the settings, its preprocessing version being the
*derived* ``Config.recorded_preprocessing_version`` — the same value ingest wrote
on the rows and ``indexer/matching.py`` queries with — so a face is only ever
ranked against a vector from the pipeline that produced it. Nothing is persisted,
no embedding is logged, and the one repository call this module makes is a read
that commits nothing.
"""

from __future__ import annotations

import logging
from typing import TYPE_CHECKING

from database.repositories import nearest_event_faces

if TYPE_CHECKING:
    from collections.abc import Iterable, Mapping, Sequence

    import numpy as np
    from numpy.typing import NDArray
    from sqlalchemy.ext.asyncio import AsyncSession

    from config import Config

logger = logging.getLogger(__name__)

# The window the first probe asks for. Large enough that a typical registration
# resolves in one indexed query — the k-th distance is already past the tolerance
# — and small enough that the planner still serves it from the HNSW index, which
# is what makes that first query cheap. A user who appears in tens of thousands
# of photographs grows past it, and for them a scan is the right answer anyway.
START_K = 1000

# How much wider each further window is. Quadratic growth in the number of rows
# per probe and logarithmic in the number of probes, so the cost bends away from
# the linear pass a fixed step would need.
GROWTH = 4


async def scan_faces(
    session: AsyncSession,
    embedding: Sequence[float] | NDArray[np.floating],
    *,
    settings: Config,
) -> list[tuple[str, str, float]]:
    """The photographs ``embedding`` appears in, as ``(event_id, photo_id, distance)``.

    One entry per photograph, at the smallest distance any of its stored faces
    has from ``embedding``, and only photographs whose face is within
    ``settings.retroactive_max_distance``. A photograph with several faces that
    resemble the user is still one entry — see the module docstring — and the
    result is ordered by ``(distance, event_id, photo_id)``, so it is a function
    of the evidence rather than of the order the database answered in.

    ``settings`` supplies the tolerance, the ceiling and the identity triple the
    rows were written under; there is no default for any of them, because each
    decides who matches whom. The preprocessing version among them is the derived
    ``Config.recorded_preprocessing_version``, which is what ingest recorded.

    **A short window still ends the scan, and it is warned about when the
    reading is ambiguous.** Fewer rows than ``k`` is this loop's proof that the
    table holds no more faces of this identity, and the proof is good enough to
    stop on: growing to the ceiling instead would spend a further probe on every
    registration, the common one that resolves in a single window included, to
    re-learn that a table of fifty photographs holds fifty. So the exit stays.
    What it may not be is *silent*, because the same short window is what
    pgvector's HNSW walk returns when its own resource budget stops it early —
    the walk reports rows, not how far it looked — and with that budget raised
    (``nearest_event_faces``) the two causes are indistinguishable from inside
    the loop: a window short of ``k`` whose farthest row is still inside the
    tolerance is either a table holding no more faces of this identity or a walk
    that stopped before reaching them, and only the first of those makes the
    answer complete. That combination is logged as a warning naming both; a
    window whose farthest row is past the tolerance proves the same completeness
    a second way and is not ambiguous at all. A table that genuinely holds fewer
    than ``k`` faces of this identity with every one of them a match warns too,
    which is the cheap side of that trade.

    An empty answer is legitimate — a user in no stored photograph — and so is an
    answer the ceiling cut short, which is warned about rather than raised: the
    photographs that were found are still worth publishing, and the warning is
    what stops the short answer from reading as a complete one. A failure from
    the query travels as itself; this stage defines no failure type of its own,
    matching the stage below it.
    """
    tolerance = settings.retroactive_max_distance
    ceiling = settings.retroactive_max_probes
    # The window starts at ``START_K`` unless the ceiling is lower, and every
    # growth is clamped to the ceiling: the bound is on what the scan may ask the
    # database for, so without the clamp the largest probe would be up to
    # ``GROWTH`` times the configured value — a 1,024,000-row window at the
    # shipped default — and the ceiling would only be noticed after it was spent.
    k = min(START_K, ceiling)
    closest: dict[tuple[str, str], float] = {}
    while True:
        rows = await nearest_event_faces(
            session,
            embedding,
            model_name=settings.face_model_name,
            model_version=settings.face_model_version,
            preprocessing_version=settings.recorded_preprocessing_version,
            k=k,
        )
        _keep_the_closest(closest, rows, tolerance=tolerance)
        # Fewer rows than the window asked for reads as "the table has no more
        # rows to give", and it is the one exit that can be taken for the wrong
        # reason: pgvector's HNSW walk stops when its own resource budget —
        # ``hnsw.max_scan_tuples``, bounded by ``hnsw.scan_mem_multiplier``
        # times ``work_mem``, both set by the probe — is spent, and a walk that
        # stopped early is indistinguishable from an exhausted table: the query
        # reports rows, not how far it looked. What tells the two apart is the
        # farthest row in hand: past the tolerance, the ordering proves by itself
        # that nothing inside was missed; still inside the tolerance, the short window
        # is the *only* reason this loop stopped, and the answer may be short.
        # That case is logged, and it is logged here rather than raised because
        # the photographs in hand are still worth publishing.
        if len(rows) < k:
            if rows and rows[-1][2] <= tolerance:
                logger.warning(
                    "the retroactive scan stopped on a window shorter than the %d it asked "
                    "for (%d rows came back) whose farthest row is at distance %r, still "
                    "inside the tolerance %r: that is either a table holding no more faces "
                    "of this identity or a walk pgvector's scan stopped early once its own "
                    "budget (hnsw.max_scan_tuples, hnsw.scan_mem_multiplier) was spent by "
                    "tuples the identity filter then discarded, and the two cannot be told "
                    "apart from here — so this answer is complete only if the table really "
                    "holds no more of them",
                    k,
                    len(rows),
                    rows[-1][2],
                    tolerance,
                )
            return _ordered_answer(closest)
        # The other exit proves completeness on its own: the rows are ordered, so
        # a k-th distance past the tolerance means every row the tolerance admits
        # is inside this window already.
        if rows[-1][2] > tolerance:
            return _ordered_answer(closest)
        if k >= ceiling:
            found = _ordered_answer(closest)
            logger.warning(
                "the retroactive scan stopped at its ceiling "
                "(retroactive_max_probes=%d) with k=%d and %d photographs in hand: the "
                "%dth nearest face is at distance %r, still inside the tolerance %r, so "
                "the answer is incomplete and the photographs past that window were "
                "never looked at",
                ceiling,
                k,
                len(found),
                k,
                rows[-1][2],
                tolerance,
            )
            return found
        k = min(k * GROWTH, ceiling)


def _keep_the_closest(
    closest: dict[tuple[str, str], float],
    rows: Iterable[tuple[str, str, float]],
    *,
    tolerance: float,
) -> None:
    """Merge one window's rows into ``closest``, keeping each photograph's smallest distance.

    The probe reports a row per stored face, and a photograph with several faces
    that resemble the user therefore arrives several times. Kept as they are,
    they would be published as several presences for one photograph, each with a
    distance of its own; the smallest is the one that says how well the user is
    matched, so it is the one kept.

    Merging into the accumulated map rather than rebuilding the answer from each
    window is what makes the answer a union across windows, and it matters
    because an HNSW top-``k`` is approximate and not monotone in ``k``: a wider
    window can omit a row a narrower one returned, so an answer rebuilt from the
    last window could lose a photograph the scan had already found — while the
    exit condition, read from that same window, still called the answer complete.
    A union cannot invent a match either: every distance pgvector returns is
    exact, and only the candidate set is approximate.

    ``0.0`` is a distance like any other — the only falsy one — so the comparison
    is against ``None`` rather than against truth, and a perfect match cannot be
    replaced by a worse face.
    """
    for event_id, photo_id, distance in rows:
        if distance > tolerance:
            continue
        photograph = (event_id, photo_id)
        current = closest.get(photograph)
        if current is None or distance < current:
            closest[photograph] = distance


def _ordered_answer(closest: Mapping[tuple[str, str], float]) -> list[tuple[str, str, float]]:
    """The accumulated minimums as the answer, ordered from the best distance.

    The ordering mirrors ``indexer/matching.py``'s collapse across a photo's
    faces: by distance first and by the identifiers after it, so two photographs
    at the same distance still have one order. Ordering the finished answer once,
    rather than each window's rows as they arrive, keeps it a function of the
    evidence rather than of which window produced a row.
    """
    return [
        (event_id, photo_id, distance)
        for (event_id, photo_id), distance in sorted(closest.items(), key=_rank)
    ]


def _rank(
    photograph: tuple[tuple[str, str], float],
) -> tuple[float, str, str]:
    """Distance first, then the event and the photograph — a total order over the answer.

    Ordering by distance alone would leave two photographs at the same distance
    in the order the database returned them, which is the order-dependence the
    sort exists to remove.
    """
    (event_id, photo_id), distance = photograph
    return distance, event_id, photo_id
