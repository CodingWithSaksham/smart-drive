import os
from types import SimpleNamespace
from unittest.mock import AsyncMock, MagicMock, patch

import pytest
from botocore.exceptions import ClientError

os.environ["JWKS_URL"] = "http://test/jwks"
os.environ["JWKS_ISSUER"] = "http://test-issuer.com"
os.environ["SQS_INDEX_QUEUE_URL"] = "http://test/index-queue"
os.environ["SQS_DLQ_URL"] = "http://test/dlq"
os.environ["S3_ALLOWED_BUCKETS"] = '["my-bucket"]'
os.environ["S3_ENDPOINT_URL"] = "https://s3.us-west-004.backblazeb2.com"
os.environ["S3_REGION"] = "us-west-004"
os.environ["S3_ACCESS_KEY_ID"] = "test-key-id"
os.environ["S3_SECRET_ACCESS_KEY"] = "test-application-key"  # noqa: S105

from s3.storage import S3Storage


def _body(*chunks: bytes) -> AsyncMock:
    """Streaming body mock: read() yields the given chunks, then EOF."""
    body = AsyncMock()
    body.__aenter__.return_value = body
    body.__aexit__.return_value = None
    body.read.side_effect = [*chunks, b""]
    return body


class _OneShotContext:
    """Mimics aiobotocore's ClientCreatorContext, which can be entered only once."""

    def __init__(self, client: AsyncMock) -> None:
        self._client = client
        self._entered = False

    async def __aenter__(self) -> AsyncMock:
        if self._entered:
            raise RuntimeError("cannot reuse already awaited coroutine")
        self._entered = True
        return self._client

    async def __aexit__(self, *exc_info: object) -> bool:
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


async def test_download_image_success(storage, s3_mocks):
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    result = await storage.download_image("s3://my-bucket/my-image.jpg")

    assert result == b"image_data"
    s3_mocks.client.head_object.assert_awaited_once_with(Bucket="my-bucket", Key="my-image.jpg")
    s3_mocks.client.get_object.assert_awaited_once_with(Bucket="my-bucket", Key="my-image.jpg")


async def test_consecutive_downloads_reuse_the_storage_instance(storage, s3_mocks):
    """Regression: client contexts are one-shot, so a cached context made every
    download after the first fail with "cannot reuse already awaited coroutine"."""
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.side_effect = [
        {"Body": _body(b"image_data")},
        {"Body": _body(b"image_data")},
    ]

    assert await storage.download_image("s3://my-bucket/one.jpg") == b"image_data"
    assert await storage.download_image("s3://my-bucket/two.jpg") == b"image_data"
    assert s3_mocks.session.create_client.call_count == 2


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


async def test_download_image_invalid_scheme(storage):
    with pytest.raises(ValueError, match="Unsupported storage reference format"):
        await storage.download_image("http://example.com/image.jpg")


async def test_download_image_missing_key(storage):
    with pytest.raises(ValueError, match="Invalid S3 URI"):
        await storage.download_image("s3://my-bucket")


async def test_download_image_preserves_leading_slash_in_key(storage, s3_mocks):
    # In s3://bucket//key only the first slash separates bucket from key, so the
    # key here is "/nested/image.jpg" — lstrip("/") would have requested the wrong object.
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"image_data")}

    await storage.download_image("s3://my-bucket//nested/image.jpg")

    s3_mocks.client.head_object.assert_awaited_once_with(
        Bucket="my-bucket", Key="/nested/image.jpg"
    )


async def test_download_image_oversized_head(storage, s3_mocks):
    s3_mocks.client.head_object.return_value = {"ContentLength": 150}
    with pytest.raises(ValueError, match="too large"):
        await storage.download_image("s3://my-bucket/large.jpg")


@pytest.mark.parametrize("error_code", ["404", "NoSuchKey"])
async def test_download_image_not_found(storage, s3_mocks, error_code):
    s3_mocks.client.head_object.side_effect = ClientError(
        {"Error": {"Code": error_code, "Message": "Not Found"}}, "HeadObject"
    )
    with pytest.raises(FileNotFoundError, match="not found in storage"):
        await storage.download_image("s3://my-bucket/missing.jpg")


async def test_download_image_unauthorized_bucket(storage):
    with pytest.raises(ValueError, match="Unauthorized bucket"):
        await storage.download_image("s3://evil-bucket/image.jpg")


async def test_download_image_unbounded_read_protection(storage, s3_mocks):
    # Head returns a valid size, but the stream turns out larger than the cap.
    s3_mocks.client.head_object.return_value = {"ContentLength": 50}
    s3_mocks.client.get_object.return_value = {"Body": _body(b"x" * 150)}

    with pytest.raises(ValueError, match="Image stream too large"):
        await storage.download_image("s3://my-bucket/my-image.jpg")
