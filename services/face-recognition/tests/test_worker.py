import os
import json
import pytest
import asyncio
from unittest.mock import AsyncMock, patch, MagicMock

os.environ["JWKS_URL"] = "http://test/jwks"
os.environ["JWKS_ISSUER"] = "http://test-issuer.com"

from worker import process_single_message, consume_queue

valid_payload = {
    "schema_version": "1.0",
    "message_id": "msg-123",
    "event_id": "evt-1",
    "image_id": "img-1",
    "storage_reference": "s3://bucket/img-1.jpg",
    "upload_timestamp": 1234567890
}

@pytest.mark.asyncio
async def test_valid_message_parsing():
    mock_session = AsyncMock()
    with patch("worker.storage.download_image", new_callable=AsyncMock) as mock_dl, \
         patch("worker.inference.extract_faces", new_callable=AsyncMock) as mock_inf:
        
        mock_inf.return_value = [[0.1]*512]
        await process_single_message(json.dumps(valid_payload), mock_session)
        
        mock_dl.assert_called_once_with("s3://bucket/img-1.jpg")
        mock_inf.assert_called_once()
        assert mock_session.execute.call_count == 3 # 1 upsert, 1 delete, 1 insert

@pytest.mark.asyncio
async def test_malformed_json():
    mock_session = AsyncMock()
    with pytest.raises(ValueError, match="Malformed JSON"):
        await process_single_message("{bad_json", mock_session)

@pytest.mark.asyncio
async def test_invalid_payload_fields():
    mock_session = AsyncMock()
    invalid_payload = valid_payload.copy()
    del invalid_payload["event_id"]
    with pytest.raises(ValueError, match="Invalid payload fields"):
        await process_single_message(json.dumps(invalid_payload), mock_session)

@pytest.mark.asyncio
async def test_unsupported_schema_version():
    mock_session = AsyncMock()
    invalid_version = valid_payload.copy()
    invalid_version["schema_version"] = "2.0"
    with pytest.raises(ValueError, match="Unsupported schema version"):
        await process_single_message(json.dumps(invalid_version), mock_session)

@pytest.mark.asyncio
async def test_database_failure_causes_rollback():
    mock_session = AsyncMock()
    mock_session.execute.side_effect = Exception("DB Connection Lost")
    
    with patch("worker.storage.download_image", new_callable=AsyncMock) as mock_dl, \
         patch("worker.inference.extract_faces", new_callable=AsyncMock) as mock_inf:
        mock_inf.return_value = [[0.1]*512]
        with pytest.raises(Exception, match="DB Connection Lost"):
            await process_single_message(json.dumps(valid_payload), mock_session)

class DummyCM:
    def __init__(self, obj=None):
        self.obj = obj
    async def __aenter__(self): return self.obj
    async def __aexit__(self, exc_type, exc, tb): pass

@pytest.mark.asyncio
async def test_sqs_message_deletion_on_success():
    stop_event = asyncio.Event()
    
    with patch("worker.get_session") as mock_get_session, \
         patch("worker.process_single_message", new_callable=AsyncMock) as mock_process, \
         patch("worker.AsyncSessionLocal") as mock_session_factory:
        
        mock_db_session = MagicMock()
        mock_db_session.begin.return_value = DummyCM()
        mock_session_factory.return_value = DummyCM(mock_db_session)
        
        mock_sqs_client = AsyncMock()
        async def mock_receive(**kwargs):
            if not stop_event.is_set():
                stop_event.set()
                return {"Messages": [{"ReceiptHandle": "receipt-123", "Body": "{}"}]}
            return {}

        mock_sqs_client.receive_message.side_effect = mock_receive
        
        mock_session_container = MagicMock()
        mock_session_container.create_client.return_value = DummyCM(mock_sqs_client)
        mock_get_session.return_value = mock_session_container
        
        await consume_queue(stop_event=stop_event, wait_time=0)
        
        mock_process.assert_called_once_with("{}", mock_db_session)
        mock_sqs_client.delete_message.assert_called_once_with(
            QueueUrl="", ReceiptHandle="receipt-123"
        )

@pytest.mark.asyncio
async def test_sqs_no_deletion_on_failure():
    stop_event = asyncio.Event()
    
    with patch("worker.get_session") as mock_get_session, \
         patch("worker.process_single_message", new_callable=AsyncMock) as mock_process, \
         patch("worker.AsyncSessionLocal") as mock_session_factory:
        
        mock_db_session = MagicMock()
        mock_db_session.begin.return_value = DummyCM()
        mock_session_factory.return_value = DummyCM(mock_db_session)
        
        mock_process.side_effect = Exception("Processing failed")
        
        mock_sqs_client = AsyncMock()
        async def mock_receive(**kwargs):
            if not stop_event.is_set():
                stop_event.set()
                return {"Messages": [{"ReceiptHandle": "receipt-123", "Body": "{}"}]}
            return {}

        mock_sqs_client.receive_message.side_effect = mock_receive
        
        mock_session_container = MagicMock()
        mock_session_container.create_client.return_value = DummyCM(mock_sqs_client)
        mock_get_session.return_value = mock_session_container
        
        await consume_queue(stop_event=stop_event, wait_time=0)
        
        mock_process.assert_called_once()
        mock_sqs_client.delete_message.assert_not_called()
