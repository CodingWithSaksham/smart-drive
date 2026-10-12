"""Retrieval from B2: the failure taxonomy, the release guarantee and the hygiene.

Every failure the adapter raises is typed, so the SQS consumer classifies it by
the type it caught instead of by a lookup table: a permanent failure publishes a
terminal ``failed`` result and deletes the message, a transient one leaves the
message for redelivery. The polarity is a ``ClassVar`` on each class, mirroring
the queue contract in ``schemas/messages.py``.

Two guarantees are asserted here beyond the classification. The response body
is released on every path, success and failure alike. And nothing a failure
renders — neither its message nor a log record — carries a credential: not the
access key signed into a request, not a secret inside a reference's userinfo,
and not the server text of a botocore error, which for a signing failure quotes
the string it signed.

aiobotocore is stubbed throughout, so these exercise this module's decisions
rather than a network.
"""

import asyncio
import builtins
import inspect
import logging
import pathlib
import traceback
from types import SimpleNamespace
from typing import Any
from unittest.mock import AsyncMock, MagicMock, patch

import pytest
from aiobotocore.session import ClientCreatorContext
from botocore.exceptions import (
    BotoCoreError,
    ClientError,
    EndpointConnectionError,
    ReadTimeoutError,
    ResponseStreamingError,
)
from botocore.parsers import ResponseParserError
from pydantic import SecretStr

import s3.storage
from s3.storage import (
    AccessDenied,
    BucketNotAllowed,
    InvalidReference,
    ObjectNotFound,
    ObjectTooLarge,
    S3Storage,
    StorageError,
    TransientStorageError,
)

pytestmark = pytest.mark.unit

# A credential, in the two shapes it can reach a log record or a failure message
# from here: quoted inside a reference, and quoted by the server. S3's
# `SignatureDoesNotMatch` really does echo the string it signed, and the string
# it signs carries the credential scope; the access key id is in it.
_ACCESS_KEY = "AKIAIOSFODNN7EXAMPLE"
_SECRET_KEY = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"  # noqa: S105
_SIGNED_URL = f"https://{_ACCESS_KEY}:{_SECRET_KEY}@s3.us-west-004.backblazeb2.com"


def _body(*chunks: bytes) -> AsyncMock:
    """Streaming body mock: read() yields the given chunks, then EOF."""
    body = AsyncMock()
    body.__aenter__.return_value = body
    body.__aexit__.return_value = None
    body.read.side_effect = [*chunks, b""]
    return body


class _OneShotContext:
    """Mimics aiobotocore's ClientCreatorContext, which can be entered only once.

    ``__aexit__`` reaches the client through ``self._client``, the way the real
    class does (``await self._client.__aexit__(...)``), so closing is observable
    on the client double rather than being a constant this class returns.

    **It is not faithful about the one failure that matters here.** The real
    ``ClientCreatorContext`` leaves ``_client`` unbound until ``__aenter__``
    resolves, so a context whose open failed cannot be closed at all and
    ``__aexit__`` raises ``AttributeError``. This double binds ``_client`` in
    ``__init__`` and is therefore closeable in every state. That is exactly why
    ``test_a_client_whose_open_failed_leaves_nothing_for_aclose_to_close`` drives
    the real aiobotocore class instead: the behaviour under test is the part this
    double smooths over.
    """

    def __init__(self, client: AsyncMock) -> None:
        self._client = client
        self._entered = False

    async def __aenter__(self) -> AsyncMock:
        if self._entered:
            raise RuntimeError("cannot reuse already awaited coroutine")
        self._entered = True
        return self._client

    async def __aexit__(self, *exc_info: object) -> bool:
        await self._client.__aexit__(*exc_info)
        return False


@pytest.fixture
def s3_mocks():
    """Patches aiobotocore so every create_client call yields a fresh one-shot context."""
    with patch("s3.storage.aiobotocore.session.get_session") as get_session:
        client = AsyncMock()
        session = MagicMock()
        session.create_client.side_effect = lambda *args, **kwargs: _OneShotContext(client)
        get_session.return_value = session
        yield SimpleNamespace(client=client, session=session)


@pytest.fixture
def storage(s3_mocks):
    return S3Storage(max_size_bytes=100)


@pytest.fixture
def disk_writes(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    """Every attempt to put something on disk, recorded rather than prevented.

    Only the write modes are recorded, so pytest's own reads of a source file —
    a traceback, a rewritten module — still go through untouched. ``builtins.open``
    alone is not enough: ``pathlib`` is the idiomatic way a future change would
    write, and it never routes through the name ``open`` — ``Path.write_text``,
    ``Path.write_bytes`` and ``Path.open`` are spied on separately. What no set
    of these primitives closes: ``io.open``, ``os.open`` and a write made by a
    subprocess each reach the disk without passing through any of them.
    """
    recorded: list[str] = []
    real_open = builtins.open
    real_path_open = pathlib.Path.open
    real_write_text = pathlib.Path.write_text
    real_write_bytes = pathlib.Path.write_bytes

    def open_spy(file: Any, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if set(mode) & set("wax+"):
            recorded.append(f"open({file!r}, mode={mode!r})")
        return real_open(file, mode, *args, **kwargs)

    def path_open_spy(self: pathlib.Path, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        if set(mode) & set("wax+"):
            recorded.append(f"Path.open({str(self)!r}, mode={mode!r})")
        return real_path_open(self, mode, *args, **kwargs)

    def write_text_spy(self: pathlib.Path, data: str, *args: Any, **kwargs: Any) -> int:
        recorded.append(f"Path.write_text({str(self)!r})")
        return real_write_text(self, data, *args, **kwargs)

    def write_bytes_spy(self: pathlib.Path, data: bytes, *args: Any, **kwargs: Any) -> int:
        recorded.append(f"Path.write_bytes({str(self)!r})")
        return real_write_bytes(self, data, *args, **kwargs)

    monkeypatch.setattr(builtins, "open", open_spy)
    monkeypatch.setattr(pathlib.Path, "open", path_open_spy)
    monkeypatch.setattr(pathlib.Path, "write_text", write_text_spy)
    monkeypatch.setattr(pathlib.Path, "write_bytes", write_bytes_spy)
    return recorded


def _client_error(
    code: str | None = None,
    *,
    status: int | None = None,
    message: str = "the request failed",
) -> ClientError:
    """A botocore ClientError shaped the way the SDK builds one."""
    error: dict[str, Any] = {"Message": message}
    if code is not None:
        error["Code"] = code
    response: dict[str, Any] = {"Error": error}
    if status is not None:
        response["ResponseMetadata"] = {"HTTPStatusCode": status}
    return ClientError(response, "HeadObject")


def _assert_not_logged(caplog: pytest.LogCaptureFixture, *needles: str) -> None:
    """Nothing in the captured records carries a needle, in either of its shapes.

    ``getMessage`` is the line a handler writes; the raw ``msg`` and ``args``
    are checked too, because a needle can sit in an argument that the message's
    format string never renders.
    """
    for record in caplog.records:
        rendered = (record.getMessage(), repr(record.msg), repr(record.args))
        for needle in needles:
            assert all(needle not in text for text in rendered), (
                f"a log record carries a credential: {needle!r} in {record.name}"
            )


def _assert_not_in_traceback(error: BaseException, *needles: str) -> None:
    """Nothing a crash handler would print carries a needle.

    The chain is part of what gets printed: a failure raised ``from`` the SDK's
    own exception renders that exception underneath it, and botocore's
    connection errors render the endpoint URL.
    """
    rendered = "".join(traceback.format_exception(type(error), error, error.__traceback__))
    for needle in needles:
        assert needle not in rendered, f"a traceback carries a credential: {needle!r}"


# --- success path, and the behaviour that was already correct -----------------


async def test_download_image_success(storage, s3_mocks):
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    result = await storage.download_image("s3://my-bucket/my-image.jpg")

    assert result == b"image_data"
    s3_mocks.client.head_object.assert_awaited_once_with(Bucket="my-bucket", Key="my-image.jpg")
    s3_mocks.client.get_object.assert_awaited_once_with(Bucket="my-bucket", Key="my-image.jpg")


async def test_consecutive_downloads_reuse_the_storage_instance(storage, s3_mocks):
    """One client for the process, not one per download.

    This test used to assert ``create_client.call_count == 2`` — a fresh client
    per call — because the adapter's comment said aiobotocore's client context
    manager is one-shot. Only *re-entering* the context manager is one-shot;
    holding one that has been entered is the supported path, and the difference
    is measurable: twelve ``head_bucket`` calls against LocalStack cost 22.6 ms
    each through a fresh client and 6.5 ms each through a held one. The
    one-shot-ness is still exercised here, because the double refuses a second
    ``__aenter__`` — a regression back to caching the *context* fails loudly.
    """
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.side_effect = [
        {"Body": _body(b"image_data")},
        {"Body": _body(b"image_data")},
    ]

    assert await storage.download_image("s3://my-bucket/one.jpg") == b"image_data"
    assert await storage.download_image("s3://my-bucket/two.jpg") == b"image_data"
    assert s3_mocks.session.create_client.call_count == 1


async def test_two_downloads_that_overlap_still_open_one_client(storage, s3_mocks):
    """The client is opened under a lock, so a concurrent batch opens one.

    A batch's jobs run under ``worker_concurrency`` and each retrieves its photo,
    so two downloads really do reach the open together. Two clients would mean
    one connection pool replaced before anything closed it — a leak, not a second
    download — and the double hands out the same client to both, so what is
    asserted is the number of opens.
    """
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    # One body per call: the streaming double hands its chunks out once, so two
    # downloads sharing one would read the second one dry.
    s3_mocks.client.get_object.side_effect = [
        {"Body": _body(b"image_data")},
        {"Body": _body(b"image_data")},
    ]

    results = await asyncio.gather(
        storage.download_image("s3://my-bucket/one.jpg"),
        storage.download_image("s3://my-bucket/two.jpg"),
    )

    assert results == [b"image_data", b"image_data"]
    assert s3_mocks.session.create_client.call_count == 1


async def test_the_client_is_closed_once_and_closing_twice_is_harmless(storage, s3_mocks):
    """The adapter releases what it opened, and says nothing if it opened nothing.

    The worker calls this once, after its loop; a process that never downloaded
    anything has no client, and an adapter closed twice must not raise.
    """
    await storage.aclose()  # nothing was ever opened

    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}
    await storage.download_image("s3://my-bucket/one.jpg")

    await storage.aclose()
    await storage.aclose()

    # The half the test's name promises and only had by construction: the context
    # is exited, and the second close is a no-op rather than a second exit. The
    # double reaches ``__aexit__`` through the client, so the count is readable
    # here; before that forwarding existed this assertion could not be written.
    assert s3_mocks.client.__aexit__.await_count == 1

    assert s3_mocks.session.create_client.call_count == 1


async def test_a_client_whose_open_failed_leaves_nothing_for_aclose_to_close(
    storage, s3_mocks
) -> None:
    """The failed open is dropped, not held half-entered for ``aclose`` to trip over.

    ``_connected`` used to assign the context to the instance *before* awaiting
    its ``__aenter__``. aiobotocore's ``ClientCreatorContext.__aexit__`` is
    ``await self._client.__aexit__(...)`` and binds that ``_client`` only inside
    a successful enter, so a context whose open failed could not be closed at
    all: ``aclose`` raised ``AttributeError`` from ``None``. In the worker that
    is the shutdown ``finally`` — ``aclose`` beside ``database.dispose`` — so the
    pool was never disposed and the entrypoint reported the attribute error as a
    failure it never anticipated, a false failure signal for what was one failed
    download.

    Measured through aiobotocore's own context class rather than a double: the
    real class is the one with the shape that made this reachable.
    """

    async def never_opens():
        raise RuntimeError("the client could not be built")

    s3_mocks.session.create_client.side_effect = lambda *args, **kwargs: ClientCreatorContext(
        never_opens()
    )

    with pytest.raises(TransientStorageError):
        await storage.download_image("s3://my-bucket/one.jpg")

    # Nothing was opened, so there is nothing to close — the adapter's own
    # contract for ``aclose``, and the one the worker's ``finally`` relies on.
    await storage.aclose()


async def test_download_image_reassembles_short_stream_chunks(storage, s3_mocks):
    """Regression: aiohttp's read(n) returns at most the bytes currently buffered,
    so a single read() silently truncated images larger than the network buffer."""
    s3_mocks.client.head_object.return_value = {"ContentLength": 10}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image", b"_data")}

    result = await storage.download_image("s3://my-bucket/my-image.jpg")

    assert result == b"image_data"


async def test_client_is_configured_for_backblaze_b2(storage, s3_mocks):
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    await storage.download_image("s3://my-bucket/my-image.jpg")

    kwargs = s3_mocks.session.create_client.call_args.kwargs
    assert kwargs["region_name"] == "us-west-004"
    assert kwargs["endpoint_url"].startswith("https://s3.us-west-004.backblazeb2.com")
    assert kwargs["aws_access_key_id"] == "test-key-id"
    assert kwargs["aws_secret_access_key"] == "test-application-key"  # noqa: S105
    assert kwargs["config"].s3 == {"addressing_style": "path"}


def _settings(**overrides: Any) -> SimpleNamespace:
    """This module's settings seam, with only the fields the adapter reads.

    Built as a namespace rather than a ``Config`` because what is under test is
    the translation at this seam: whatever the settings carry for the pair —
    ``None``, an empty string, an empty ``SecretStr`` — the adapter has to turn
    it into the SDK's own vocabulary (``aws_access_key_id`` present or absent).
    ``Config`` would not accept half of the values below by design; the
    configuration-side rule, that a half-set pair is refused at startup, is
    asserted in ``tests/unit/test_config.py``.
    """
    return SimpleNamespace(
        b2_endpoint_url=None,
        b2_region="us-west-004",
        s3_allowed_buckets=["my-bucket"],
        b2_access_key_id=overrides.get("b2_access_key_id"),
        b2_secret_access_key=overrides.get("b2_secret_access_key"),
    )


@pytest.mark.parametrize(
    ("access_key_id", "secret"),
    [
        pytest.param(None, None, id="neither-configured"),
        pytest.param("", None, id="empty-access-key"),
        pytest.param(None, SecretStr(""), id="empty-secret"),
        pytest.param("", SecretStr(""), id="both-empty"),
    ],
)
def test_an_empty_credential_half_passes_no_credentials_at_all(
    monkeypatch: pytest.MonkeyPatch, access_key_id, secret
):
    """A partial pair is not a credential set, whichever half is empty.

    Both accidents were real. An access key with no secret reached the SDK as a
    partial pair, which botocore refuses with ``PartialCredentialsError`` on
    every single call — a ``BotoCoreError``, so transient, retried to the redrive
    limit and never fetched. And both-empty reached it as a credential set that
    signs every request with nothing, which comes back ``403``. The fix is one
    rule rather than two: an empty value is unset, and an unset half means the
    pair is not passed at all, leaving the documented ``AWS_*`` chain in charge.
    """
    monkeypatch.setattr(
        "s3.storage.config", _settings(b2_access_key_id=access_key_id, b2_secret_access_key=secret)
    )

    assert s3.storage._credentials() == {}


def test_a_complete_credential_pair_is_passed_whole(monkeypatch: pytest.MonkeyPatch):
    """The positive control: the rule is "both or neither", not "never"."""
    monkeypatch.setattr(
        "s3.storage.config",
        _settings(b2_access_key_id="key-id", b2_secret_access_key=SecretStr("application-key")),
    )

    assert s3.storage._credentials() == {
        "aws_access_key_id": "key-id",
        "aws_secret_access_key": "application-key",
    }


async def test_the_client_is_built_without_credentials_when_the_pair_is_unset(
    monkeypatch: pytest.MonkeyPatch, storage, s3_mocks
):
    """What "unset" has to mean at the client, not only at the helper.

    The documented local path is this one: no B2 credentials anywhere, so the
    client is built with no credential arguments and aiobotocore's standard
    ``AWS_*`` environment variables and credential chain supply them. Passing
    ``None`` for either would be a different thing — an explicit empty
    credential rather than an absent one.
    """
    monkeypatch.setattr("s3.storage.config", _settings())
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    await storage.download_image("s3://my-bucket/my-image.jpg")

    kwargs = s3_mocks.session.create_client.call_args.kwargs
    assert "aws_access_key_id" not in kwargs
    assert "aws_secret_access_key" not in kwargs


def test_the_adapter_carries_no_size_cap_of_its_own():
    """``max_size_bytes`` has no default, so the deployment's setting is the only source.

    The default was a second copy of ``MAX_IMAGE_SIZE_MB`` — the drift
    ``Config.max_image_size_bytes`` already exists to prevent — and it was
    invisible precisely where it mattered: a walk of the deployment's storage
    policy that built the adapter with no argument validated 20 MiB whatever the
    setting said. A required argument makes a caller that forgot it fail where
    the adapter is built. This asserts the absence of the default, because
    putting one back is otherwise a one-character edit that nothing notices.
    """
    parameter = inspect.signature(S3Storage).parameters["max_size_bytes"]

    assert parameter.default is inspect.Parameter.empty


@pytest.mark.parametrize(
    ("reference", "key"),
    [
        # Only the first slash separates bucket from key, so the key here is
        # "/nested/image.jpg" — lstrip("/") would have requested the wrong object.
        pytest.param("s3://my-bucket//nested/image.jpg", "/nested/image.jpg", id="doubled-slash"),
        # urlparse splits a query off the path, and the contract carrying the key
        # refuses nothing but a scheme: these are keys a producer may send.
        pytest.param("s3://my-bucket/events/1/p.jpg?raw=1", "events/1/p.jpg?raw=1", id="query"),
        pytest.param("s3://my-bucket/events/1/p#1.jpg", "events/1/p#1.jpg", id="fragment"),
        pytest.param("s3://my-bucket/events/1/a\tb.jpg", "events/1/a\tb.jpg", id="tab"),
        # The docstring above names tabs *and newlines*, and only the tab was
        # here. urlparse strips both from the path, so this is the other half of
        # the same claim: a key read out of `parsed.path` would be cut here too,
        # and the fetch would silently target a different object.
        pytest.param("s3://my-bucket/events/1/a\nb.jpg", "events/1/a\nb.jpg", id="newline"),
    ],
)
async def test_the_key_is_everything_after_the_bucket_taken_literally(
    storage, s3_mocks, reference, key
):
    """The key is what the message named, character for character.

    ``urlparse`` does not merely split the query and the fragment off the path —
    it strips tabs and newlines out of it too — so a key read back out of
    ``parsed.path`` is cut at the first such character and the fetch silently
    targets a *different* object than the message named. Only the first slash
    separates the bucket from the key, which is what keeps a key that begins
    with one intact.
    """
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    await storage.download_image(reference)

    s3_mocks.client.head_object.assert_awaited_once_with(Bucket="my-bucket", Key=key)


# --- one class per trigger, each with the polarity the consumer acts on -------


@pytest.mark.parametrize("error_code", ["404", "NoSuchKey"])
async def test_a_missing_object_is_permanent(storage, s3_mocks, error_code):
    s3_mocks.client.head_object.side_effect = _client_error(error_code, status=404)

    with pytest.raises(ObjectNotFound) as raised:
        await storage.download_image("s3://my-bucket/missing.jpg")

    assert raised.value.permanent is True
    assert ObjectNotFound.code == "object_not_found"


async def test_a_404_status_without_a_code_is_permanent(storage, s3_mocks):
    """The status is the more robust of the two signals, so it stands alone."""
    s3_mocks.client.head_object.side_effect = _client_error(status=404)

    with pytest.raises(ObjectNotFound):
        await storage.download_image("s3://my-bucket/missing.jpg")


@pytest.mark.parametrize(
    "error_code", ["403", "AccessDenied", "SignatureDoesNotMatch", "InvalidAccessKeyId"]
)
async def test_a_credential_refusal_is_transient(storage, s3_mocks, error_code):
    """Transient, because what has to change for it to succeed is a credential.

    The permanent mark this used to carry is what made a credential rotation
    discard photos: the consumer published a terminal ``failed`` result and
    deleted the message on the first delivery, so a ten-second outage removed
    every in-flight photo with no redelivery and no DLQ entry. The polarity is
    argued on the class; this is the arithmetic of it — the same failure has to
    come back as something the consumer retries.
    """
    s3_mocks.client.head_object.side_effect = _client_error(error_code, status=403)

    with pytest.raises(AccessDenied) as raised:
        await storage.download_image("s3://my-bucket/private.jpg")

    assert raised.value.permanent is False
    assert AccessDenied.code == "access_denied"


async def test_a_refusal_the_adapter_does_not_recognise_is_still_permanent(storage, s3_mocks):
    """An unrecognised 4xx will answer the same way next time: it is not worth a retry.

    The base class carries the polarity for exactly this case, so the consumer
    never has to handle a bare exception it cannot classify.
    """
    s3_mocks.client.head_object.side_effect = _client_error(
        "InvalidRequest", status=400, message="bad request"
    )

    with pytest.raises(StorageError) as raised:
        await storage.download_image("s3://my-bucket/odd.jpg")

    assert type(raised.value) is StorageError
    assert raised.value.permanent is True
    assert raised.value.code == "storage_error"


async def test_a_bucket_outside_the_allow_list_is_permanent(storage, s3_mocks):
    with pytest.raises(BucketNotAllowed) as raised:
        await storage.download_image("s3://evil-bucket/image.jpg")

    assert raised.value.permanent is True
    assert BucketNotAllowed.code == "bucket_not_allowed"
    s3_mocks.session.create_client.assert_not_called()


async def test_an_oversized_object_is_permanent_and_never_fetched(storage, s3_mocks):
    """The guard reads head_object, so the body is never requested at all.

    The body is configured even though the guard means it is never reached: an
    unconfigured mock makes ``read`` return a truthy non-bytes object forever, so
    a regression that drops the guard would spin here rather than fail. Measured —
    with the guard replaced by ``if False:`` this test hangs instead of going red,
    which is a CI timeout misread as infrastructure rather than a regression.
    """
    s3_mocks.client.head_object.return_value = {"ContentLength": 150}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    with pytest.raises(ObjectTooLarge) as raised:
        await storage.download_image("s3://my-bucket/large.jpg")

    assert raised.value.permanent is True
    assert ObjectTooLarge.code == "object_too_large"
    s3_mocks.client.get_object.assert_not_awaited()


async def test_a_stream_past_the_cap_is_permanent_and_stops_reading(storage, s3_mocks):
    """head_object can lie about the size; the read is what makes the cap bind."""
    body = _body(b"x" * 150)
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": body}

    with pytest.raises(ObjectTooLarge):
        await storage.download_image("s3://my-bucket/lying.jpg")

    assert body.read.await_count == 1


@pytest.mark.parametrize(
    ("reference", "reason"),
    [
        ("http://example.com/image.jpg", "not s3"),
        ("s3://my-bucket", "no key"),
        ("s3:///image.jpg", "no bucket"),
        ("s3://[unbalanced/image.jpg", "unbalanced bracket"),
        ("", "empty"),
    ],
)
async def test_a_malformed_reference_is_permanent(storage, s3_mocks, reference, reason):
    with pytest.raises(InvalidReference) as raised:
        await storage.download_image(reference)

    assert raised.value.permanent is True
    assert InvalidReference.code == "invalid_reference"
    # A reference this module cannot parse never reaches the network.
    s3_mocks.session.create_client.assert_not_called()


@pytest.mark.parametrize(
    ("error_code", "status"),
    [
        ("InternalError", 500),
        ("ServiceUnavailable", 503),
        ("SlowDown", 503),
        ("RequestTimeout", 400),
        (None, 503),  # a bare 5xx with nothing else in the response
    ],
)
async def test_a_server_failure_is_transient(storage, s3_mocks, error_code, status):
    """The one class the consumer must retry, so it must not be permanent."""
    s3_mocks.client.head_object.side_effect = _client_error(error_code, status=status)

    with pytest.raises(TransientStorageError) as raised:
        await storage.download_image("s3://my-bucket/image.jpg")

    assert raised.value.permanent is False
    assert TransientStorageError.code == "transient_storage_error"


@pytest.mark.parametrize(
    "failure",
    [
        EndpointConnectionError(endpoint_url="https://s3.us-west-004.backblazeb2.com"),
        ReadTimeoutError(endpoint_url="https://s3.us-west-004.backblazeb2.com"),
        ResponseStreamingError(error=OSError("connection reset by peer")),
        ConnectionResetError("connection reset by peer"),
        TimeoutError("the request timed out"),
    ],
    ids=["endpoint", "read-timeout", "streaming", "reset", "timeout"],
)
async def test_a_connection_failure_is_transient(storage, s3_mocks, failure):
    s3_mocks.client.head_object.side_effect = failure

    with pytest.raises(TransientStorageError) as raised:
        await storage.download_image("s3://my-bucket/image.jpg")

    assert raised.value.permanent is False


async def test_a_stream_that_breaks_mid_body_is_transient(storage, s3_mocks):
    body = _body()
    body.read.side_effect = ResponseStreamingError(error=OSError("connection reset by peer"))
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": body}

    with pytest.raises(TransientStorageError):
        await storage.download_image("s3://my-bucket/image.jpg")


@pytest.mark.parametrize(
    "failure",
    [
        ValueError("invalid literal for int() with base 10: 'not-a-size'"),
        ResponseParserError("unable to parse the response"),
    ],
    ids=["value-error", "parser-error"],
)
async def test_a_response_that_cannot_be_parsed_is_transient(storage, s3_mocks, failure):
    """botocore parses a response outside aiobotocore's own error handling, so a
    malformed one surfaces as a plain ``ValueError`` — or botocore's own
    ``ResponseParserError``, which is not a ``BotoCoreError`` either.

    Neither reaches the two clauses that existed before this one, so without it
    this failure left the adapter untyped and unclassifiable, and a consumer
    that classifies by type had nothing to catch. It is worth another delivery:
    a permanent mark would discard the photo silently, while a retry that cannot
    succeed ends up in the DLQ where someone can see it.
    """
    s3_mocks.client.head_object.side_effect = failure

    with pytest.raises(TransientStorageError) as raised:
        await storage.download_image("s3://my-bucket/image.jpg")

    assert type(raised.value) is TransientStorageError
    assert raised.value.permanent is False
    assert raised.value.__cause__ is None


def test_a_parse_failure_is_not_a_boto_error_and_cancellation_is_not_an_exception():
    """The two facts the clause above rests on, pinned against the installed SDK.

    ``ResponseParserError`` derives from ``Exception`` directly, and
    ``CancelledError`` derives from ``BaseException`` — which is why a clause
    catching ``Exception`` covers the first and cannot swallow the second.
    """
    assert not issubclass(ResponseParserError, BotoCoreError)
    assert not issubclass(ValueError, BotoCoreError)
    assert not issubclass(asyncio.CancelledError, Exception)


async def test_a_cancelled_download_is_not_swallowed_by_the_catch_all(storage, s3_mocks):
    """Cancellation is not a failure and must not be reported as one.

    ``asyncio.CancelledError`` is a ``BaseException``, so the clause that types
    everything else cannot reach it: a consumer cancelled mid-download keeps its
    cancellation instead of having it turned into a redelivery.
    """
    s3_mocks.client.head_object.side_effect = asyncio.CancelledError()

    with pytest.raises(asyncio.CancelledError):
        await storage.download_image("s3://my-bucket/image.jpg")


def test_every_failure_class_is_a_storage_error_with_its_own_code_and_polarity():
    """The table the consumer classifies against: one code per failure, and the
    retryable half is the credential refusal and the transport failure.

    Both are listed here with their polarity so a change to either is a change to
    a table someone had to read, rather than a one-line edit in a class nobody
    was looking at. ``AccessDenied`` is transient for the reason argued on the
    class — an operator repairs a credential, and the alternative discards the
    photo silently — and everything else is a property of the request, which the
    next delivery repeats character for character.
    """
    taxonomy = [
        ObjectNotFound,
        AccessDenied,
        BucketNotAllowed,
        ObjectTooLarge,
        InvalidReference,
        TransientStorageError,
    ]

    assert [error.code for error in taxonomy] == [
        "object_not_found",
        "access_denied",
        "bucket_not_allowed",
        "object_too_large",
        "invalid_reference",
        "transient_storage_error",
    ]
    assert all(issubclass(error, StorageError) for error in taxonomy)
    assert [error.permanent for error in taxonomy] == [True, False, True, True, True, False]
    assert StorageError.permanent is True
    assert len({error.code for error in taxonomy}) == len(taxonomy)


# --- the body is released on every path ---------------------------------------


async def test_the_body_is_released_on_the_success_path(storage, s3_mocks):
    body = _body(b"image_data")
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": body}

    await storage.download_image("s3://my-bucket/image.jpg")

    assert body.__aexit__.await_count == 1


async def test_the_body_is_released_when_the_stream_cap_trips(storage, s3_mocks):
    body = _body(b"x" * 150)
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": body}

    with pytest.raises(ObjectTooLarge):
        await storage.download_image("s3://my-bucket/image.jpg")

    assert body.__aexit__.await_count == 1


async def test_the_body_is_released_when_the_stream_breaks(storage, s3_mocks):
    body = _body()
    body.read.side_effect = ResponseStreamingError(error=OSError("connection reset by peer"))
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": body}

    with pytest.raises(TransientStorageError):
        await storage.download_image("s3://my-bucket/image.jpg")

    assert body.__aexit__.await_count == 1


# --- credentials never reach a message or a log record ------------------------


async def test_a_client_error_message_and_headers_never_reach_a_log_or_the_failure(
    storage, s3_mocks, caplog
):
    """The adversarial shape: the credential is in the error the SDK hands over.

    A rendered ClientError puts the server's own message into the record, and a
    signing failure's message is the signed string — credential scope included.
    """
    s3_mocks.client.head_object.side_effect = ClientError(
        {
            "Error": {
                "Code": "SignatureDoesNotMatch",
                "Message": (
                    "The request signature we calculated does not match the signature you "
                    f"provided. StringToSign: AWS4-HMAC-SHA256 ...Credential={_ACCESS_KEY}"
                    "/20261011/us-west-004/s3/aws4_request..."
                ),
            },
            "ResponseMetadata": {
                "HTTPStatusCode": 403,
                "HTTPHeaders": {"authorization": f"AWS4-HMAC-SHA256 Credential={_ACCESS_KEY}/..."},
            },
        },
        "HeadObject",
    )

    with caplog.at_level(logging.DEBUG), pytest.raises(AccessDenied) as raised:
        await storage.download_image("s3://my-bucket/private.jpg")

    assert caplog.records  # positive control: the failure does log something
    assert _ACCESS_KEY not in str(raised.value)
    _assert_not_in_traceback(raised.value, _ACCESS_KEY, _SECRET_KEY)
    _assert_not_logged(caplog, _ACCESS_KEY)


async def test_an_unknown_error_code_is_not_quoted_in_the_log(storage, s3_mocks, caplog):
    """Only a code this module recognises is echoed; anything else is named.

    The code is server text, so a response can put anything at all there — the
    credential below is the extreme, and it must not survive into a record.
    """
    credential_shaped_code = f"{_ACCESS_KEY}:{_SECRET_KEY}"
    s3_mocks.client.head_object.side_effect = _client_error(credential_shaped_code, status=400)

    with caplog.at_level(logging.DEBUG), pytest.raises(StorageError):
        await storage.download_image("s3://my-bucket/image.jpg")

    assert caplog.records
    _assert_not_logged(caplog, _ACCESS_KEY, _SECRET_KEY)


async def test_a_known_error_code_is_still_named_in_the_log(storage, s3_mocks, caplog):
    """The hygiene above must not be bought by logging nothing at all."""
    s3_mocks.client.head_object.side_effect = _client_error("SlowDown", status=503)

    with caplog.at_level(logging.DEBUG), pytest.raises(TransientStorageError):
        await storage.download_image("s3://my-bucket/image.jpg")

    assert "SlowDown" in caplog.text


async def test_a_reference_carrying_credentials_never_reaches_a_log_or_the_failure(storage, caplog):
    """The other place a credential can arrive: pasted into the reference.

    ``s3://KEY:SECRET@bucket/key`` parses with the pair in its netloc, so an
    error that quotes the bucket quotes the credential with it.
    """
    reference = f"s3://{_ACCESS_KEY}:{_SECRET_KEY}@evil-bucket/photo.jpg"

    with caplog.at_level(logging.DEBUG), pytest.raises(BucketNotAllowed) as raised:
        await storage.download_image(reference)

    assert caplog.records
    assert _ACCESS_KEY not in str(raised.value)
    assert _SECRET_KEY not in str(raised.value)
    _assert_not_in_traceback(raised.value, _ACCESS_KEY, _SECRET_KEY)
    _assert_not_logged(caplog, _ACCESS_KEY, _SECRET_KEY)


async def test_an_unparseable_reference_carrying_credentials_never_reaches_a_log_or_the_failure(
    storage, caplog
):
    """The parser's own refusal can quote what it refused.

    ``urlparse`` raises a ``ValueError`` for a netloc it cannot read, and one of
    its messages quotes the netloc verbatim — which is where a reference's
    userinfo lives. The clause that catches it drops the exception rather than
    chaining it, so neither the failure nor the traceback carries one.

    The needle is the access key alone: the secret key in this file contains
    slashes, which end the netloc before the character that makes it unreadable
    is reached.
    """
    # chr(0x2100) NFKC-normalises to "a/c", which is what makes the netloc
    # unreadable to urlparse.
    reference = f"s3://{_ACCESS_KEY}@{chr(0x2100)}ucket/photo.jpg"

    with caplog.at_level(logging.DEBUG), pytest.raises(InvalidReference) as raised:
        await storage.download_image(reference)

    assert caplog.records
    assert raised.value.permanent is True
    assert raised.value.__cause__ is None
    assert _ACCESS_KEY not in str(raised.value)
    _assert_not_in_traceback(raised.value, _ACCESS_KEY)
    _assert_not_logged(caplog, _ACCESS_KEY)


async def test_a_connection_failure_never_carries_its_endpoint_into_a_log(
    storage, s3_mocks, caplog
):
    """botocore renders the endpoint URL into a connection error, so a chained
    traceback or a logged exception object would carry whatever is in it."""
    s3_mocks.client.head_object.side_effect = EndpointConnectionError(endpoint_url=_SIGNED_URL)

    with caplog.at_level(logging.DEBUG), pytest.raises(TransientStorageError) as raised:
        await storage.download_image("s3://my-bucket/image.jpg")

    assert caplog.records
    assert _ACCESS_KEY not in str(raised.value)
    _assert_not_in_traceback(raised.value, _ACCESS_KEY, _SECRET_KEY)
    _assert_not_logged(caplog, _ACCESS_KEY, _SECRET_KEY)


async def test_a_failure_the_adapter_cannot_name_logs_its_type_and_not_its_message(
    storage, s3_mocks, caplog
):
    """The catch-all names the type and never the exception.

    A parse failure's text is response content of any shape, so the same rule
    the transport clause follows applies here: the type is the part a reader
    acts on, and the exception object itself carries the rest.
    """
    s3_mocks.client.head_object.side_effect = ValueError(f"could not parse {_ACCESS_KEY}")

    with caplog.at_level(logging.DEBUG), pytest.raises(TransientStorageError) as raised:
        await storage.download_image("s3://my-bucket/image.jpg")

    assert "ValueError" in caplog.text
    assert _ACCESS_KEY not in str(raised.value)
    _assert_not_in_traceback(raised.value, _ACCESS_KEY)
    _assert_not_logged(caplog, _ACCESS_KEY)


# --- nothing is persisted ------------------------------------------------------


def test_the_disk_spy_sees_the_pathlib_idiom(disk_writes, tmp_path):
    """Positive control: a spy is only evidence if it catches the write it misses.

    ``Path.write_text``, ``Path.write_bytes`` and ``Path.open`` do not go through
    the name ``open``, so a spy that patched only ``builtins.open`` would report
    "nothing written" while a file lands on disk. Reads stay unrecorded.
    """
    (tmp_path / "text.txt").write_text("x")
    (tmp_path / "bytes.bin").write_bytes(b"x")
    with (tmp_path / "stream.txt").open("w") as handle:
        handle.write("x")
    after_writes = list(disk_writes)

    (tmp_path / "text.txt").read_text()
    with (tmp_path / "text.txt").open("rb") as handle:
        handle.read()

    assert any("Path.write_text" in record for record in after_writes)
    assert any("Path.write_bytes" in record for record in after_writes)
    assert any(record.startswith("Path.open(") for record in after_writes)
    assert disk_writes == after_writes  # reads are not recorded


async def test_a_download_writes_nothing_to_disk_and_asks_storage_for_no_write(
    storage, s3_mocks, disk_writes
):
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    await storage.download_image("s3://my-bucket/image.jpg")

    assert disk_writes == []
    for operation in ("put_object", "delete_object", "copy_object", "upload_fileobj"):
        assert not getattr(s3_mocks.client, operation).await_count


def test_the_adapter_holds_no_reference_to_the_database_layer():
    """The module scope holds no name that reaches the database layer.

    This is the database half of "a download writes nothing", and it checks
    exactly one thing: the names the module binds, under the spellings it would
    bind them with. It is not a proof — a function-local
    ``from database.session import get_session`` would satisfy it, and so does a
    module-scope ``from database.session import create_session_factory``, whose
    bound name is the symbol and not the path. What it catches is an import
    whose bound name carries one of the words below.
    """
    names = set(vars(s3.storage))
    assert {"S3Storage", "aiobotocore"} <= names  # positive control
    assert not [
        name
        for name in names
        if any(word in name.lower() for word in ("database", "repository", "sqlalchemy", "engine"))
    ]
