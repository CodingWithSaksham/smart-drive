import json
import pytest
from unittest.mock import AsyncMock, patch
from worker import process_single_message, consume_queue

valid_payload = {
    "schema_version": "1.0",
    "message_id": "msg-123",
    "event_id": "evt-123",
    "image_id": "img-123",
    "storage_reference": "s3://bucket/test.jpg",
    "upload_timestamp": 1234567890
}

@pytest.mark.asyncio
async def test_worker_passes_bytes_to_inference():
    mock_session = AsyncMock()
    with patch("worker.storage.download_image", new_callable=AsyncMock) as mock_dl, \
         patch("worker.inference.extract_faces", new_callable=AsyncMock) as mock_inf:
        
        mock_dl.return_value = b"test_bytes"
        mock_inf.return_value = [[0.1] * 512]
        
        await process_single_message(json.dumps(valid_payload), mock_session)
        
        mock_dl.assert_called_once_with("s3://bucket/test.jpg")
        mock_inf.assert_called_once_with(b"test_bytes")

@pytest.mark.asyncio
async def test_worker_storage_missing_object_no_ack():
    mock_session = AsyncMock()
    with patch("worker.storage.download_image", new_callable=AsyncMock) as mock_dl:
        mock_dl.side_effect = FileNotFoundError("Missing object")
        
        with pytest.raises(FileNotFoundError, match="Missing object"):
            await process_single_message(json.dumps(valid_payload), mock_session)
            
        # The exception propagates, which in consume_queue will trigger rollback 
        # and skip sqs.delete_message. (This rollback/skip is asserted in test_sqs_no_deletion_on_failure).

@pytest.mark.asyncio
async def test_worker_storage_oversized_no_ack():
    mock_session = AsyncMock()
    with patch("worker.storage.download_image", new_callable=AsyncMock) as mock_dl:
        mock_dl.side_effect = ValueError("Image too large: 99999999 bytes")
        
        with pytest.raises(ValueError, match="Image too large"):
            await process_single_message(json.dumps(valid_payload), mock_session)
