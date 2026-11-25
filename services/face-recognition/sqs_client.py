"""The SQS client both processes build, from the one place that decides how.

Two processes run from this image and both talk to the same queue: the API sends
the scan request a registration asks for (``main.SqsScanRequester``), and the
worker consumes jobs and publishes results and presences (``indexer.sqs``). Each
of them used to construct its own client — the same ``get_session``, the same
``create_client`` and the same two arguments, copied — so the copy was the risk:
a region or an endpoint override applied to one process left the other talking
to different queues, and nothing anywhere would notice. The API would answer
201 for a registration whose scan was enqueued where its own worker is not
listening, and the user would wait for photographs that are never looked for.

The region and the endpoint are the deployment's and come from the settings
singleton. Credentials deliberately do not: they are resolved by botocore's
standard chain — a task role in the real deployment, ``AWS_*`` in a local run —
which is the same rule ``s3/storage.py`` follows, and the reason there is no
key-pair setting for SQS anywhere in this service.

**The bounds are the other thing this one place decides, and they are not
botocore's.** A client built without a config carries the SDK's defaults: sixty
seconds to connect, sixty to read, and retries on top of both — so one send
against an endpoint that accepts the connection and then says nothing can hold
its caller for minutes while no failure is ever raised. Both processes have a
caller built exactly that way: a registration awaits its send before it answers
201 (``api.signup``, where the flow bounds its own await as well), and the worker
publishes inside a job it gives 120 seconds to
(``config.job_timeout_seconds``). The numbers below are small against both, and
they are here rather than in ``config`` because no deployment's answer is a
different order of magnitude — a regional SQS endpoint handshakes in a fraction
of the two seconds and answers a ``SendMessage`` in tens of milliseconds, so
there is no policy in them to hand to an operator.
"""

from __future__ import annotations

from typing import TYPE_CHECKING

import aiobotocore.session
from botocore.config import Config as BotocoreConfig

if TYPE_CHECKING:
    from aiobotocore.session import ClientCreatorContext

    from config import Config

# How long one attempt may spend establishing the connection and then waiting
# for its answer. Botocore's default is a minute for each — the same order as the
# whole job timeout above this client — while a live regional endpoint needs
# milliseconds for both, so two and three are already generous.
_CONNECT_TIMEOUT_SECONDS = 2
_READ_TIMEOUT_SECONDS = 3

# How many attempts a send gets, the first one included. Two is one retry: enough
# to ride out a connection a pool has just let go of or a throttled moment, and
# never enough to turn a dead endpoint into a second full timeout. The key is the
# spelled-out ``total_max_attempts`` on purpose — botocore's older
# ``max_attempts`` means one more attempt than it says, an off-by-one this file
# would otherwise have to be read against the SDK's source to know.
_TOTAL_ATTEMPTS = 2


def create_sqs_client(settings: Config, *, long_poll: bool = False) -> ClientCreatorContext:
    """This deployment's SQS client, as the context manager its owner enters and closes.

    Returned unentered because the two processes hold it for different spans and
    each ends it itself: the lifespan wraps its whole serving life in it, so a
    registration in flight still has a queue, and the worker opens it around the
    job loop and closes it after the last batch. Entering it is what builds the
    real client and resolves the credential chain, which is why both entrypoints
    do that at a point they choose — the worker not until the face model has
    loaded, the API before it serves.

    **Every send runs under the bounds above, which is what makes a stalled queue
    a delay rather than a hang.** Two attempts of a two-second connect and a
    three-second read is ten seconds of timeouts, plus a retry delay that
    ``standard`` mode keeps under a fifth of a second for anything but a
    throttle — a fraction of the 120 seconds a worker gives one job, with the
    registration that awaits a send before its 201 (``api.signup``) bounding that
    await a second time, and harder.

    ``long_poll`` is the worker's: its receive waits up to
    ``sqs_wait_time_seconds`` for a message before SQS answers, so a read bound
    shorter than that times out on every empty queue. Its read timeout is the
    poll plus the usual three seconds; its sends are still bounded, at the
    default 20-second poll two attempts of 2 + 23 seconds, inside the job timeout. The API never
    receives, so it keeps the tight bound.
    """
    read_timeout = _READ_TIMEOUT_SECONDS + (settings.sqs_wait_time_seconds if long_poll else 0)
    session = aiobotocore.session.get_session()
    return session.create_client(
        "sqs",
        region_name=settings.sqs_region,
        endpoint_url=str(settings.sqs_endpoint_url) if settings.sqs_endpoint_url else None,
        config=BotocoreConfig(
            connect_timeout=_CONNECT_TIMEOUT_SECONDS,
            read_timeout=read_timeout,
            retries={"mode": "standard", "total_max_attempts": _TOTAL_ATTEMPTS},
        ),
    )
