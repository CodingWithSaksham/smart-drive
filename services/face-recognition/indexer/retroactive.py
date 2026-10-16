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

The tolerance is applied here, in Python, to rows the database did not filter: a
range predicate on the embedding (``embedding <=> :query <= tolerance``) is
measured to plan as a Seq Scan on this table and no setting changes that
(``docs/retroactive-matching.md`` §2). The query is likewise not scoped by
``event_id``: every event is wanted at once and grouped downstream (§3), and
asking album by album would lose the events the user had forgotten. Nothing here
sets ``hnsw.iterative_scan`` either — it matters only once the identity triple
post-filters, which is after the first model upgrade (§5) — so the walk and the
filter stay as measured.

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
from another's because of machine load. It is also not a result cap: it is only
reachable when the window is full of matches, which is the case a scan is
supposed to serve.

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
    from collections.abc import Iterable, Sequence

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

    An empty answer is legitimate — a user in no stored photograph — and so is an
    answer the ceiling cut short, which is warned about rather than raised: the
    photographs that were found are still worth publishing, and the warning is
    what stops the short answer from reading as a complete one. A failure from
    the query travels as itself; this stage defines no failure type of its own,
    matching the stage below it.
    """
    tolerance = settings.retroactive_max_distance
    k = START_K
    while True:
        rows = await nearest_event_faces(
            session,
            embedding,
            model_name=settings.face_model_name,
            model_version=settings.face_model_version,
            preprocessing_version=settings.recorded_preprocessing_version,
            k=k,
        )
        found = _closest_per_photograph(row for row in rows if row[2] <= tolerance)
        if len(rows) < k or (rows and rows[-1][2] > tolerance):
            return found
        if k >= settings.retroactive_max_probes:
            logger.warning(
                "the retroactive scan stopped at its ceiling "
                "(retroactive_max_probes=%d) with k=%d and %d photographs in hand: the "
                "%dth nearest face is at distance %r, still inside the tolerance %r, so "
                "the answer is incomplete and the photographs past that window were "
                "never looked at",
                settings.retroactive_max_probes,
                k,
                len(found),
                k,
                rows[-1][2],
                tolerance,
            )
            return found
        k *= GROWTH


def _closest_per_photograph(
    rows: Iterable[tuple[str, str, float]],
) -> list[tuple[str, str, float]]:
    """One row per ``(event_id, photo_id)``, at the smallest distance seen for it.

    The probe reports a row per stored face, and a photograph with several faces
    that resemble the user therefore arrives several times. Kept as they are,
    they would be published as several presences for one photograph, each with a
    distance of its own; the smallest is the one that says how well the user is
    matched, so it is the one kept.

    The ordering mirrors ``indexer/matching.py``'s collapse across a photo's
    faces: by distance first and by the identifiers after it, so two photographs
    at the same distance still have one order and the result does not depend on
    the order the rows arrived in. ``0.0`` is a distance like any other — the
    only falsy one — so the comparison is against ``None`` rather than against
    truth, and a perfect match cannot be replaced by a worse one.
    """
    closest: dict[tuple[str, str], float] = {}
    for event_id, photo_id, distance in rows:
        photograph = (event_id, photo_id)
        current = closest.get(photograph)
        if current is None or distance < current:
            closest[photograph] = distance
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
