"""Assemble a finished job's result and hand it to the results queue.

The last stage of the pipeline: detection has counted the faces, matching has
turned them into registered users, and this module writes the answer into the
shape Events reads and gives it to whatever publishes it. It decides nothing —
the status follows from whether the caller handed over a failure code, the count
and the matches are the caller's, and the time is the moment of publication —
because the stage above, the queue consumer (Task 14), is the one that classifies
failures and already knows what happened.

**The payload's shape is the guarantee, and the shape is the contract's.**
``ResultMessage`` carries a declared ``message_type``, three correlation strings,
a count, a list of ``{user_id, distance}`` and a code, and nothing else: it
forbids unknown fields at every level, and this module fills exactly those
fields. So nothing else can
reach the wire whatever the caller hands over. The job's ``bucket`` and
``object_key`` — the one place a photo, a credential or a signed URL could live —
are never copied. A ``Match`` subclass that also knows a name, an image or a
vector is serialised by the contract's own ``Match`` schema, so only the id and
the distance are written. A job subclass carrying image bytes has nowhere for
them to land. That is all asserted on the serialised body rather than on the
model, because the body is what goes on the queue.

**The failure code is an argument, not a lookup** (R56). ``error`` is whatever
machine-readable code the caller classified the failure into — ``None`` for a
completed job — and this module neither builds nor renames that mapping, because
the exceptions on this path are not uniform: ``InferenceError`` and
``IncompatibleVectorError`` carry neither a ``code`` nor a ``permanent``, unlike
the pipeline's own failures, so the classification (R50) belongs to the consumer,
the layer that catches them.

**A publish failure propagates.** The caller must not acknowledge the input
message when the result never reached the queue: that is the crash window
``processed_jobs`` exists to cover, and a message that is not acknowledged is
redelivered rather than lost. So nothing here catches, retries, or reports
success on the way out — an exception from the publisher is the caller's to
classify — and the only thing this module returns is ``None``, meaning "the
publisher accepted the body", not a status a caller might test instead.

Ordering is not this stage's either. ``match_faces`` (Task 12) already orders the
collapsed list by ascending distance with the user id as the tiebreak, and the
list is passed through exactly as given: sorting a second time here would be a
guard that never fires against that stage, and would hide the day its rule
changed.
"""

from __future__ import annotations

import time
from typing import TYPE_CHECKING, Protocol

from schemas.messages import SCHEMA_VERSION, ResultMessage

if TYPE_CHECKING:
    from collections.abc import Sequence

    from schemas.messages import JobMessage, Match


class Publisher(Protocol):
    """The one thing this stage needs: somewhere to put the serialised body.

    A callable rather than a queue client, and the narrowest form of one. Task 14
    hands in its SQS send, the tests hand in a stub, and neither this module nor
    its callers gain a registry, a factory or a configured publisher to choose
    between (R57). It takes the body as it goes on the wire, so the serialised
    bytes exist in one place — here, where the contract wrote them.
    """

    async def __call__(self, body: str) -> None:
        """Send ``body`` to the results queue, or raise."""
        ...


async def publish_result(
    job: JobMessage,
    *,
    publisher: Publisher,
    faces_detected: int = 0,
    matches: Sequence[Match] = (),
    error: str | None = None,
) -> None:
    """Publish the terminal result for ``job``; return once the queue has it.

    ``faces_detected`` and ``matches`` are what the stages before this one
    found. Zero and empty are real answers, published as ``completed`` rather
    than skipped, so Events can tell "processed, nothing found" from "still
    pending" — a result that is never sent reads as a job still in flight.
    ``error`` is the code the caller classified a permanent failure into, and it
    is also what decides ``status``: the two fields cannot disagree, because only
    one of them is passed in. A failure that never got as far as counting faces
    or matching any leaves the defaults, which are the truthful values for a job
    that produced nothing; one that failed later passes what it knew.

    ``processed_at`` is unix seconds at the moment of publication, and nothing
    injects it. It used to be a keyword a caller could override, for the one
    caller that was a test: no production path ever passed it, and the test that
    existed to exercise it asserted only that the override worked. A test that
    wants the whole body compared rather than the body minus a clock reading
    excludes the field instead (``tests/integration/test_contracts_e2e.py``
    already does), and the field's own value and type are pinned separately by
    ``tests/unit/indexer/test_results.py``.

    The body handed to ``publisher`` is the contract's own serialisation, and a
    failure from that call propagates unchanged; see the module docstring for why
    it must not be swallowed. Nothing is returned: the publisher's acceptance is
    the absence of an exception, and there is deliberately no value here for a
    caller to test before acknowledging the input message.
    """
    result = ResultMessage(
        message_type="result",
        schema_version=SCHEMA_VERSION,
        job_key=job.job_key,
        event_id=job.event_id,
        photo_id=job.photo_id,
        status="failed" if error is not None else "completed",
        faces_detected=faces_detected,
        matches=list(matches),
        error=error,
        processed_at=int(time.time()),
    )
    await publisher(result.model_dump_json())
