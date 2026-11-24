"""Hand one match a retroactive scan found to the results queue as a presence.

A user registered after an event, the scan (``indexer/retroactive.py``) looked
every stored event face up against their embedding, and this module writes one
of those findings into the shape Events reads and gives it to whatever publishes
it. It decides nothing: the event, the photograph, the user and the distance are
the caller's, and the one thing it adds is the moment of publication.

**A presence is not a result, which is why this is a module of its own.** The
two send on the same queue under different ``message_type`` values and answer
different questions: ``indexer/results.py`` writes the ``ResultMessage`` for a
job this service was asked to process, and this writes a ``PresenceMessage`` for
a match that already existed when the user registered — nothing here was ever a
job, so nothing here carries a ``job_key`` or a status. Events applies the two
by different rules, and a body built by the wrong assembler is a body the
consumer cannot use; so neither module holds both shapes, and the wire type is
what tells them apart.

**The payload's shape is the guarantee, and the shape is the contract's.**
``PresenceMessage`` declares the type, the version, the stored face's two
identifiers, the user, the distance and the time, and nothing else: it forbids
unknown fields at every level, and this module fills exactly those fields from
the arguments it was handed. So nothing else can reach the wire whatever the
caller holds — no crop, no embedding, no name, no signed URL, none of which has
a field to land in. ``event_id`` and ``photo_id`` are the two the photo was
indexed under rather than a location, which is what lets the consumer find the
photo to attach the match to without a second lookup this service would have to
be trusted with.

**The score is a distance, never a ``confidence``.** It is the scan's own cosine
comparison — lower is better — so a field called confidence would invert the
ranking, and the contract refuses the name for that reason; nothing on this path
relabels it.

**One message, and it is the one handed in.** The collapse to a single entry per
photograph, at the smallest distance any of its stored faces has, has already
happened in the scan (``indexer/retroactive.py``), so this stage neither batches
nor deduplicates: it sees one photograph, and a second rule over evidence it
cannot see would be a guard that never fires against that stage — and would hide
the day that stage's rule changed.

**A publish failure propagates.** The caller records the scan as done only after
every presence reached the queue: a match whose message was never sent has to
look exactly like what it is — an unacknowledged message that SQS will redeliver
— rather than a scan that passed and lost the photographs silently. So nothing
here catches, retries, or reports success on the way out; an exception from the
publisher is the caller's to classify. The only thing this module returns is
``None``, meaning "the publisher accepted the body", not a status a caller might
test instead.
"""

from __future__ import annotations

import time
from typing import TYPE_CHECKING

from schemas.messages import SCHEMA_VERSION, PresenceMessage

if TYPE_CHECKING:
    # The runtime import only exists for pydantic's validation of the model's
    # own annotations (see ``schemas/messages.py``); the protocol and the uuid
    # here are annotations on a function whose body never resolves them.
    from uuid import UUID

    from indexer.results import Publisher


async def publish_presence(
    *,
    publisher: Publisher,
    event_id: str,
    photo_id: str,
    user_id: UUID,
    distance: float,
) -> None:
    """Publish one match as a presence; return once the queue has it.

    Every argument is what the scan found: the photo's two identifiers as it was
    indexed under, the user it found there, and the distance between that stored
    face and the user's embedding. All four are keyword-only, because a
    positional call could transpose the two ids and attach a match to the wrong
    photograph without anything failing.

    ``matched_at`` is unix seconds at the moment of publication, set here, and
    nothing injects it — the same rule ``processed_at`` follows in
    ``indexer/results.py``, and for the same reason: no production path ever
    overrode it, and a caller-controlled stamp would make the field say nothing
    about when the message was published.

    The body handed to ``publisher`` is the contract's own serialisation, and a
    failure from that call propagates unchanged; see the module docstring for why
    it must not be swallowed. Nothing is returned: the publisher's acceptance is
    the absence of an exception, and there is deliberately no value here for a
    caller to test before recording the scan as done.
    """
    presence = PresenceMessage(
        message_type="presence",
        schema_version=SCHEMA_VERSION,
        event_id=event_id,
        photo_id=photo_id,
        user_id=user_id,
        distance=distance,
        matched_at=int(time.time()),
    )
    await publisher(presence.model_dump_json())
