"""Match a photo's faces against the registered index, one collapsed list out.

The stage between detection and result assembly: :mod:`indexer.pipeline` hands
over one embedding per face, and this module asks the index which registered
users each of them resembles. What leaves is one list of
:class:`~schemas.messages.Match` per photo — an id and a distance — with every
user appearing once, at that user's smallest distance across the photo's faces.

**The threshold and the neighbour cap are not applied here.** ``nearest_users``
already does both, in SQL: it restricts the index to the requested
``model_name``/``model_version``/``preprocessing_version`` identity, orders by
cosine distance, keeps the ``k`` nearest and drops rows past ``max_distance``.
This module passes the deployment's configured values through to it and takes
the answer as given. The preprocessing version among them is the *derived* one
(``Config.recorded_preprocessing_version``), so the detection model and jitter
settings that move the encoding are part of the identity this stage asks for —
a second place that composed its own would be the drift the derivation exists to
remove. A second ``<=`` or a second ``.limit()`` here would be a
guard that never fires against the current repository — and the day the
repository's own behaviour changed, that guard would hide it. The values come
from the injected settings and from nowhere else: ``match_max_distance`` and
``match_neighbours`` are required with no code default precisely so that this
stage cannot supply a tolerance of its own (#16).

**A lower distance is a better match, and nothing here inverts it.** The
distance is the index's own cosine comparison, passed through unchanged; the
result carries no confidence and no other score, either of which would rank the
other way round (#15, #25). The collapsed list is ordered by ascending distance,
with the user id as the tiebreak, so two users at the same distance still have
one order: the whole result is deterministic, not just one face's candidates,
and it does not depend on the order the faces or their candidates arrived in.
The distances are finite, so that ordering is a total order rather than one with
a NaN loose in it. The finiteness is a property of the vectors and not a
re-check here: both sides of every comparison are refused if they are non-finite
or have no direction — a stored embedding by ``api/signup.py``, a detected
face's vector by :func:`indexer.pipeline.detect_faces` — and the ``vector(128)``
column refuses a non-finite element on input. Nothing here re-checks it.

**No faces and no qualifying candidates are both valid answers**, and both come
back as an empty list. A photo with no faces never queries the index at all —
there is nothing to compare — so an incompatible index cannot turn a legitimate
no-face photo into a failed job; the first job that has a face reports it. A
face whose nearest users are all past the threshold is a face that matched
nobody.

This stage defines no failure type of its own, and renames none it is handed.
The conditions that can fail here already have types:
:class:`~database.repositories.IncompatibleVectorError` when stored embeddings
exist but none belong to the configured identity — permanent, because no
redelivery can change which vectors are stored (#27) — and the database's own
failures for the transient half. They travel as themselves, because the consumer
classifies by the type it caught; an empty match list in their place would let
"the stored vectors came from another encoding" read as "nobody matched". One
violation is left untyped on purpose: were the repository to return something
that is not a ``(user_id, distance)`` pair, building the contract's ``Match``
would raise pydantic's own ``ValidationError`` — a broken contract rather than a
condition of the job, and one carrying no ``code`` and no ``permanent`` to
classify.

Nothing is persisted, and no embedding is logged or kept.
"""

from __future__ import annotations

from typing import TYPE_CHECKING

from database.repositories import nearest_users
from schemas.messages import Match

if TYPE_CHECKING:
    from collections.abc import Sequence
    from uuid import UUID

    from sqlalchemy.ext.asyncio import AsyncSession

    from config import Config
    from indexer.inference import DetectedFace


async def match_faces(
    session: AsyncSession,
    faces: Sequence[DetectedFace],
    *,
    settings: Config,
) -> list[Match]:
    """The users ``faces`` resemble, one entry each, at the closest distance.

    Each face is queried on its own — the faces are the units the index compares,
    and one session serves one statement at a time — and the per-face answers are
    unioned by ``user_id``, keeping the smallest distance seen for each user. The
    result is then ordered by ``(distance, user_id)``, which makes it a function
    of the evidence alone: neither the order the faces were detected in nor the
    order the database answered in survives into the answer.

    ``faces`` is the previous stage's output type, so the two stages share one
    vocabulary and no caller has to strip vectors out before asking. The
    configured neighbour count, distance cap and model identity are forwarded
    unchanged — the identity's preprocessing version being the derived
    ``Config.recorded_preprocessing_version``, which is the one the registration
    flow writes — and ``session`` is used only to run the query. A failure from
    the query ends the job without a partial result; see the module docstring for
    which failures those are and why none of them is renamed.
    """
    closest: dict[UUID, float] = {}
    for face in faces:
        candidates = await nearest_users(
            session,
            face.embedding,
            model_name=settings.face_model_name,
            model_version=settings.face_model_version,
            preprocessing_version=settings.recorded_preprocessing_version,
            k=settings.match_neighbours,
            max_distance=settings.match_max_distance,
        )
        for user_id, distance in candidates:
            current = closest.get(user_id)
            if current is None or distance < current:
                closest[user_id] = distance

    return [
        Match(user_id=user_id, distance=distance)
        for user_id, distance in sorted(closest.items(), key=_rank)
    ]


def _rank(candidate: tuple[UUID, float]) -> tuple[float, UUID]:
    """Distance first, then user id — a total order over the collapsed set.

    Ordering by distance alone would leave two users at the same distance in the
    order the faces reached them, which is the order-dependence the collapse
    exists to remove; the id is the only other value a match carries, so it is
    what the tie is broken by.
    """
    user_id, distance = candidate
    return distance, user_id
