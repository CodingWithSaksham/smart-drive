"""Download images from S3-compatible object storage (production: Backblaze B2)."""

import logging
from urllib.parse import urlparse

import aiobotocore.session
from aiobotocore.config import AioConfig
from botocore.exceptions import ClientError

from config import config

logger = logging.getLogger(__name__)

# Path-style addressing plus SigV4 is what the Backblaze B2 S3 API documents.
_S3_CLIENT_CONFIG = AioConfig(s3={"addressing_style": "path"}, signature_version="s3v4")

_DOWNLOAD_CHUNK_SIZE = 64 * 1024


class S3Storage:
    """Downloads images from S3-compatible storage. Only supports s3:// URIs."""

    def __init__(self, max_size_bytes: int = 20 * 1024 * 1024) -> None:
        self.max_size_bytes = max_size_bytes
        self._session = aiobotocore.session.get_session()

    async def download_image(self, storage_reference: str) -> bytes:
        if not storage_reference.startswith("s3://"):
            logger.error("Unsupported storage reference format. Only s3:// is supported.")
            raise ValueError("Unsupported storage reference format.")

        parsed = urlparse(storage_reference)
        bucket = parsed.netloc
        # Only the first slash separates the bucket from the key; the key itself
        # is taken literally (like the AWS CLI), so no percent-decoding.
        key = parsed.path.removeprefix("/")

        if not bucket or not key:
            raise ValueError("Invalid S3 URI.")

        if bucket not in config.s3_allowed_buckets:
            logger.error("Unauthorized bucket access attempt: %s", bucket)
            raise ValueError(f"Unauthorized bucket: {bucket}")

        try:
            # A fresh client per call: aiobotocore's client context manager is
            # one-shot, so caching one on the instance makes every download
            # after the first fail with "cannot reuse already awaited coroutine".
            async with self._session.create_client(
                "s3",
                region_name=config.b2_region,
                endpoint_url=str(config.b2_endpoint_url) if config.b2_endpoint_url else None,
                aws_access_key_id=config.b2_access_key_id,
                aws_secret_access_key=(
                    config.b2_secret_access_key.get_secret_value()
                    if config.b2_secret_access_key
                    else None
                ),
                config=_S3_CLIENT_CONFIG,
            ) as client:
                # Head first so an oversized object is rejected before transfer.
                head = await client.head_object(Bucket=bucket, Key=key)
                size = head.get("ContentLength", 0)
                if size > self.max_size_bytes:
                    logger.error("Image size %s exceeds maximum %s", size, self.max_size_bytes)
                    raise ValueError(f"Image too large: {size} bytes")

                response = await client.get_object(Bucket=bucket, Key=key)
                async with response["Body"] as stream:
                    # read() returns only what the transport has buffered, so
                    # loop until EOF; cap the total so a lying ContentLength
                    # can't make us buffer more than max_size_bytes.
                    image_bytes = bytearray()
                    while chunk := await stream.read(_DOWNLOAD_CHUNK_SIZE):
                        image_bytes.extend(chunk)
                        if len(image_bytes) > self.max_size_bytes:
                            logger.error(
                                "Image stream exceeded maximum size of %s bytes during download",
                                self.max_size_bytes,
                            )
                            raise ValueError("Image stream too large")
                    return bytes(image_bytes)

        except ClientError as e:
            error_code = e.response.get("Error", {}).get("Code")
            if error_code in ("404", "NoSuchKey"):
                logger.error("Image object not found in storage.")
                raise FileNotFoundError("Image not found in storage.") from e
            logger.error("S3 ClientError: %s", e)
            raise
