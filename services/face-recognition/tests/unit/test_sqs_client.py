"""Unit tests for the SQS client both processes build, in ``sqs_client``.

One function, and what it decides is what every send in this service runs under:
which queue client the deployment talks to, and what that client is allowed to
spend on one call. The session is the seam — ``aiobotocore``'s own
``get_session`` — so what is under test is what the client was asked for, not a
client built here: the real one resolves a credential chain and opens a
connection, and neither belongs in a unit test.
"""

from __future__ import annotations

from typing import Any

import pytest

import sqs_client
from config import config

pytestmark = pytest.mark.unit


class StubSession:
    """``aiobotocore``'s session, reduced to the one client this service asks it for.

    The client itself is never built: ``create_client`` here records the
    arguments and returns a placeholder, so the assertions read the request the
    process would have made.
    """

    def __init__(self) -> None:
        self.service: str | None = None
        self.arguments: dict[str, Any] = {}

    def create_client(self, service: str, **kwargs: Any) -> str:
        self.service = service
        self.arguments = kwargs
        return "the client"


@pytest.fixture
def session(monkeypatch: pytest.MonkeyPatch) -> StubSession:
    """The session ``create_sqs_client`` builds from, replaced."""
    stub = StubSession()
    monkeypatch.setattr(sqs_client.aiobotocore.session, "get_session", lambda: stub)
    return stub


def test_the_client_is_built_for_sqs_against_the_deployments_region_and_endpoint(
    session: StubSession,
) -> None:
    """The address is the deployment's, and it is the whole of what is configurable.

    A client built for real AWS against a LocalStack deployment fails every send,
    and the endpoint override is what a local run has instead of a region alone —
    the same pair ``s3/storage.py`` takes, for the same reason.
    """
    sqs_client.create_sqs_client(config)

    assert session.service == "sqs"
    assert session.arguments["region_name"] == config.sqs_region
    assert session.arguments["endpoint_url"] == str(config.sqs_endpoint_url)


def test_every_send_runs_under_bounds_rather_than_botocores_defaults(
    session: StubSession,
) -> None:
    """One send cannot outlast the caller that awaits it, and the numbers say how.

    Botocore's defaults are a minute to connect, a minute to read and retries on
    top of both, and both callers of this client are shaped so an unbounded send
    is a hang: a registration awaits its scan request before it answers 201, and
    the worker publishes inside the 120 seconds it gives one job — so one stalled
    publish could spend the whole of that budget before anything raised, and the
    registration would wait for minutes with nothing to report at all.

    The upstream half is asserted as arithmetic rather than as three numbers:
    attempts times the two timeouts, against the job timeout the worker runs
    under. That is the relationship the values were chosen for — an order of
    magnitude of headroom — so a retune that broke it fails here even if it kept
    the shape. The values themselves are pinned as well, because they are the
    decision.
    """
    sqs_client.create_sqs_client(config)

    bounds = session.arguments["config"]
    assert bounds.connect_timeout == 2
    assert bounds.read_timeout == 3
    assert bounds.retries["mode"] == "standard"
    assert bounds.retries["total_max_attempts"] == 2

    worst_case_send = bounds.retries["total_max_attempts"] * (
        bounds.connect_timeout + bounds.read_timeout
    )
    assert worst_case_send < config.job_timeout_seconds / 10


def test_the_workers_long_poll_returns_inside_its_read_timeout(
    session: StubSession,
) -> None:
    """A receive waits up to the poll before SQS answers, so the read bound must cover it.

    With the plain three-second bound a 20-second long poll on an empty queue
    timed out on every receive, and the worker restarted in a loop on its first
    deploy. Its sends stay bounded under the job timeout all the same.
    """
    sqs_client.create_sqs_client(config, long_poll=True)

    bounds = session.arguments["config"]
    assert bounds.read_timeout > config.sqs_wait_time_seconds
    worst_case_send = bounds.retries["total_max_attempts"] * (
        bounds.connect_timeout + bounds.read_timeout
    )
    assert worst_case_send < config.job_timeout_seconds
