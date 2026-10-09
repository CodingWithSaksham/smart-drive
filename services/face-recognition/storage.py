import logging
from abc import ABC, abstractmethod
from typing import Protocol
from urllib.parse import urlparse
import aiobotocore.session
from botocore.exceptions import ClientError
from config import config

logger = logging.getLogger(__name__)

class StorageAdapter(ABC):
    @abstractmethod
    async def download_image(self, storage_reference: str) -> bytes:
        pass

class S3StorageAdapter(StorageAdapter):
    """
    Downloads images from S3 using the provided storage_reference.
    Only supports s3:// URIs.
    """
    def __init__(self, max_size_bytes: int = 20 * 1024 * 1024):
        self.session = aiobotocore.session.get_session()
        self.max_size_bytes = max_size_bytes
        self.s3_client_context = self.session.create_client(
            's3',
            region_name=config.aws_region,
            endpoint_url=str(config.aws_endpoint_url) if config.aws_endpoint_url else None
        )

    async def download_image(self, storage_reference: str) -> bytes:
        if not storage_reference.startswith("s3://"):
            logger.error("Unsupported storage reference format. Only s3:// is supported.")
            raise ValueError("Unsupported storage reference format.")
            
        parsed = urlparse(storage_reference)
        bucket = parsed.netloc
        key = parsed.path.lstrip('/')
        
        if not bucket or not key:
            raise ValueError("Invalid S3 URI.")
            
        if bucket not in config.s3_allowed_buckets:
            logger.error(f"Unauthorized bucket access attempt: {bucket}")
            raise ValueError(f"Unauthorized bucket: {bucket}")
            
        try:
            async with self.s3_client_context as client:
                # Get object metadata first to check size
                head = await client.head_object(Bucket=bucket, Key=key)
                size = head.get('ContentLength', 0)
                
                if size > self.max_size_bytes:
                    logger.error(f"Image size {size} exceeds maximum {self.max_size_bytes}")
                    raise ValueError(f"Image too large: {size} bytes")
                
                response = await client.get_object(Bucket=bucket, Key=key)
                async with response['Body'] as stream:
                    # Read one byte more than max to detect if it exceeds the limit
                    image_bytes = await stream.read(self.max_size_bytes + 1)
                    if len(image_bytes) > self.max_size_bytes:
                        logger.error(f"Image stream exceeded maximum size of {self.max_size_bytes} bytes during download")
                        raise ValueError(f"Image stream too large")
                    return image_bytes
                    
        except ClientError as e:
            error_code = e.response.get("Error", {}).get("Code")
            if error_code in ("404", "NoSuchKey"):
                logger.error("Image object not found in storage.")
                raise FileNotFoundError("Image not found in storage.")
            logger.error(f"S3 ClientError: {e}")
            raise
        except Exception as e:
            logger.error(f"Unexpected storage error: {e}")
            raise

class FakeStorageAdapter(StorageAdapter):
    """Used for testing without AWS credentials."""
    async def download_image(self, storage_reference: str) -> bytes:
        if not storage_reference.startswith("s3://"):
            raise ValueError("Unsupported format.")
        if "missing" in storage_reference:
            raise FileNotFoundError("Missing object.")
        if "oversized" in storage_reference:
            raise ValueError("Image too large.")
        return b"fake_image_bytes"
