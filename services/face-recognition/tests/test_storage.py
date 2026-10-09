import pytest
from unittest.mock import MagicMock, AsyncMock, patch
from botocore.exceptions import ClientError
from storage import S3StorageAdapter

@pytest.fixture
def adapter():
    with patch("storage.aiobotocore.session.get_session") as mock_get_session:
        mock_client = AsyncMock()
        mock_client.head_object = AsyncMock()
        mock_client.get_object = AsyncMock()
        
        mock_client.__aenter__.return_value = mock_client
        mock_client.__aexit__.return_value = None
        
        mock_session = MagicMock()
        mock_session.create_client.return_value = mock_client
        mock_get_session.return_value = mock_session
        
        a = S3StorageAdapter(max_size_bytes=100)
        a._mock_client = mock_client
        yield a

@pytest.mark.asyncio
async def test_download_image_success(adapter):
    adapter._mock_client.head_object.return_value = {'ContentLength': 50}
    
    mock_body = AsyncMock()
    mock_body.__aenter__.return_value = mock_body
    mock_body.__aexit__.return_value = None
    mock_body.read.return_value = b"image_data"
    
    adapter._mock_client.get_object.return_value = {'Body': mock_body}
    
    result = await adapter.download_image("s3://my-bucket/my-image.jpg")
    assert result == b"image_data"
    adapter._mock_client.head_object.assert_called_once_with(Bucket="my-bucket", Key="my-image.jpg")
    adapter._mock_client.get_object.assert_called_once_with(Bucket="my-bucket", Key="my-image.jpg")

@pytest.mark.asyncio
async def test_download_image_invalid_scheme(adapter):
    with pytest.raises(ValueError, match="Unsupported storage reference format"):
        await adapter.download_image("http://example.com/image.jpg")

@pytest.mark.asyncio
async def test_download_image_oversized_head(adapter):
    adapter._mock_client.head_object.return_value = {'ContentLength': 150}
    with pytest.raises(ValueError, match="too large"):
        await adapter.download_image("s3://my-bucket/large.jpg")

@pytest.mark.asyncio
async def test_download_image_not_found(adapter):
    error_response = {'Error': {'Code': '404', 'Message': 'Not Found'}}
    adapter._mock_client.head_object.side_effect = ClientError(error_response, 'HeadObject')
    
    with pytest.raises(FileNotFoundError, match="not found in storage"):
        await adapter.download_image("s3://my-bucket/missing.jpg")

@pytest.mark.asyncio
async def test_download_image_unauthorized_bucket(adapter):
    with pytest.raises(ValueError, match="Unauthorized bucket"):
        await adapter.download_image("s3://evil-bucket/image.jpg")

@pytest.mark.asyncio
async def test_download_image_unbounded_read_protection(adapter):
    # Head returns valid size (e.g. lied about the size)
    adapter._mock_client.head_object.return_value = {'ContentLength': 50}
    
    mock_body = AsyncMock()
    mock_body.__aenter__.return_value = mock_body
    mock_body.__aexit__.return_value = None
    # Read returns more bytes than max_size_bytes (100)
    mock_body.read.return_value = b"x" * 150
    
    adapter._mock_client.get_object.return_value = {'Body': mock_body}
    
    with pytest.raises(ValueError, match="Image stream too large"):
        await adapter.download_image("s3://my-bucket/my-image.jpg")
