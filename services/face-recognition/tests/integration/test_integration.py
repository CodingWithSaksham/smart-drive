import pytest
import os
import json
import asyncio
from sqlalchemy.ext.asyncio import create_async_engine
from sqlalchemy import text
import aiobotocore.session
from unittest.mock import patch, MagicMock

from config import config
from worker import process_single_message, AsyncSessionLocal
from storage import S3StorageAdapter
from inference import InferenceEngine
import database.models as models

pytestmark = pytest.mark.skipif(
    os.getenv("CI") is None,
    reason="Integration tests require a running Docker environment (LocalStack + PostgreSQL)."
)

# Helper fixture to setup the database schema since we can now safely apply it ephemerally.
@pytest.fixture(autouse=True)
async def setup_db():
    # In CI, alembic is run by the workflow before tests.
    # We truncate the tables between tests.
    engine = create_async_engine(config.postgres_dsn.unicode_string())
    async with engine.begin() as conn:
        await conn.execute(text("TRUNCATE TABLE event_faces, event_photos, user_profiles CASCADE;"))
    yield
    await engine.dispose()

@pytest.fixture
def mock_inference():
    """Provides a deterministic fake inference implementation as requested for infrastructure tests."""
    engine = InferenceEngine(expected_dim=128)
    engine._initialized = True
    
    async def fake_extract(image_bytes):
        # Deterministically return a single 128d face based on length of bytes
        import numpy as np
        emb = np.ones(128, dtype=np.float32) * (len(image_bytes) / 100.0)
        return [emb.tolist()]
        
    engine.extract_faces = fake_extract
    return engine

@pytest.fixture
async def s3_setup():
    """Sets up a test bucket in LocalStack S3 and returns the client."""
    session = aiobotocore.session.get_session()
    async with session.create_client('s3', region_name=config.aws_region, endpoint_url=str(config.aws_endpoint_url)) as s3:
        bucket = config.s3_allowed_buckets[0]
        try:
            await s3.create_bucket(Bucket=bucket)
        except Exception:
            pass
        yield s3, bucket

@pytest.fixture
async def sqs_setup():
    """Sets up Source and DLQ queues in LocalStack SQS."""
    session = aiobotocore.session.get_session()
    async with session.create_client('sqs', region_name=config.aws_region, endpoint_url=str(config.aws_endpoint_url)) as sqs:
        dlq_resp = await sqs.create_queue(QueueName="test-dlq")
        dlq_url = dlq_resp['QueueUrl']
        dlq_attrs = await sqs.get_queue_attributes(QueueUrl=dlq_url, AttributeNames=['QueueArn'])
        dlq_arn = dlq_attrs['Attributes']['QueueArn']
        
        redrive_policy = json.dumps({"deadLetterTargetArn": dlq_arn, "maxReceiveCount": "1"})
        src_resp = await sqs.create_queue(
            QueueName="test-src", 
            Attributes={"RedrivePolicy": redrive_policy, "VisibilityTimeout": "0"}
        )
        src_url = src_resp['QueueUrl']
        
        yield sqs, src_url, dlq_url
        
        await sqs.delete_queue(QueueUrl=src_url)
        await sqs.delete_queue(QueueUrl=dlq_url)

@pytest.mark.asyncio
async def test_end_to_end_successful_processing(s3_setup, mock_inference):
    """
    1. Valid SQS message -> storage retrieval -> inference boundary -> database persistence -> SQS acknowledgement.
    """
    s3, bucket = s3_setup
    img_bytes = b"test_image_data"
    await s3.put_object(Bucket=bucket, Key="e2e.jpg", Body=img_bytes)
    
    payload = json.dumps({
        "event_id": "evt-100",
        "image_id": "img-200",
        "image_url": f"s3://{bucket}/e2e.jpg",
        "taken_at": 1690000000
    })
    
    # Mock the SQS message
    message = {"Body": payload, "ReceiptHandle": "receipt-123"}
    
    sqs_mock = MagicMock()
    sqs_mock.delete_message = MagicMock()
    
    storage = S3StorageAdapter(max_size_bytes=100)
    
    # Process
    await process_single_message(sqs_mock, config.sqs_index_queue_url, message, storage, mock_inference)
    
    # Assert Acknowledgement
    sqs_mock.delete_message.assert_called_once()
    
    # Assert Database Persistence
    engine = create_async_engine(config.postgres_dsn.unicode_string())
    async with AsyncSessionLocal(bind=engine) as session:
        # Check event_photos
        result = await session.execute(text("SELECT * FROM event_photos WHERE event_id='evt-100'"))
        photo = result.fetchone()
        assert photo is not None
        
        # Check event_faces
        result = await session.execute(text("SELECT * FROM event_faces WHERE event_id='evt-100'"))
        faces = result.fetchall()
        assert len(faces) == 1
    await engine.dispose()

@pytest.mark.asyncio
async def test_database_failure_rollback_no_ack(s3_setup, mock_inference):
    """
    2. Database failure -> transaction rollback -> no acknowledgement.
    """
    s3, bucket = s3_setup
    await s3.put_object(Bucket=bucket, Key="db_fail.jpg", Body=b"data")
    
    payload = json.dumps({
        "event_id": "evt-fail",
        "image_id": "img-fail",
        "image_url": f"s3://{bucket}/db_fail.jpg"
    })
    
    message = {"Body": payload, "ReceiptHandle": "receipt-fail"}
    sqs_mock = MagicMock()
    storage = S3StorageAdapter(max_size_bytes=100)
    
    # Force a database failure by patching AsyncSessionLocal
    with patch("worker.AsyncSessionLocal") as mock_session_maker:
        mock_session = MagicMock()
        mock_session.begin.return_value.__aenter__.return_value = mock_session
        mock_session.execute.side_effect = Exception("Simulated DB Failure")
        mock_session_maker.return_value.__aenter__.return_value = mock_session
        
        await process_single_message(sqs_mock, "queue_url", message, storage, mock_inference)
    
    # Assert No Acknowledgement
    sqs_mock.delete_message.assert_not_called()

@pytest.mark.asyncio
async def test_idempotent_reprocessing(s3_setup, mock_inference):
    """
    3. Reprocessing the same image -> no duplicate or stale face records.
    """
    s3, bucket = s3_setup
    await s3.put_object(Bucket=bucket, Key="idempotent.jpg", Body=b"data1")
    
    payload = json.dumps({
        "event_id": "evt-idem",
        "image_id": "img-idem",
        "image_url": f"s3://{bucket}/idempotent.jpg"
    })
    message = {"Body": payload, "ReceiptHandle": "receipt-idem"}
    sqs_mock = MagicMock()
    storage = S3StorageAdapter(max_size_bytes=100)
    
    # Process First Time
    await process_single_message(sqs_mock, "queue_url", message, storage, mock_inference)
    
    # Process Second Time
    await process_single_message(sqs_mock, "queue_url", message, storage, mock_inference)
    
    # Verify no duplicates
    engine = create_async_engine(config.postgres_dsn.unicode_string())
    async with AsyncSessionLocal(bind=engine) as session:
        result = await session.execute(text("SELECT COUNT(*) FROM event_faces WHERE event_id='evt-idem'"))
        count = result.scalar()
        assert count == 1
    await engine.dispose()

@pytest.mark.asyncio
async def test_s3_failures_no_ack(s3_setup, mock_inference):
    """
    4. S3 missing-object, unauthorized-bucket, and oversized-object failures -> no acknowledgement.
    """
    s3, bucket = s3_setup
    sqs_mock = MagicMock()
    storage = S3StorageAdapter(max_size_bytes=10) # Small size limit
    
    # A. Missing Object
    msg_missing = {"Body": json.dumps({"event_id": "e", "image_id": "i", "image_url": f"s3://{bucket}/missing.jpg"}), "ReceiptHandle": "r1"}
    await process_single_message(sqs_mock, "q", msg_missing, storage, mock_inference)
    sqs_mock.delete_message.assert_not_called()
    
    # B. Unauthorized Bucket
    msg_unauth = {"Body": json.dumps({"event_id": "e", "image_id": "i", "image_url": "s3://evil-bucket/img.jpg"}), "ReceiptHandle": "r2"}
    await process_single_message(sqs_mock, "q", msg_unauth, storage, mock_inference)
    sqs_mock.delete_message.assert_not_called()
    
    # C. Oversized Object
    await s3.put_object(Bucket=bucket, Key="oversized.jpg", Body=b"x"*50)
    msg_large = {"Body": json.dumps({"event_id": "e", "image_id": "i", "image_url": f"s3://{bucket}/oversized.jpg"}), "ReceiptHandle": "r3"}
    await process_single_message(sqs_mock, "q", msg_large, storage, mock_inference)
    sqs_mock.delete_message.assert_not_called()

@pytest.mark.asyncio
async def test_actual_sqs_dlq_redrive(sqs_setup):
    """
    5. Malformed messages and repeated processing failures -> actual DLQ redrive.
    """
    sqs, src_url, dlq_url = sqs_setup
    
    # Send a malformed payload
    await sqs.send_message(QueueUrl=src_url, MessageBody="invalid_json_body")
    
    # Real worker polling simulation - fails to process, so it doesn't delete
    storage = S3StorageAdapter(max_size_bytes=100)
    mock_inference = MagicMock()
    
    resp1 = await sqs.receive_message(QueueUrl=src_url, MaxNumberOfMessages=1)
    msg = resp1['Messages'][0]
    await process_single_message(sqs, src_url, msg, storage, mock_inference)
    
    # Message should redrive to DLQ because maxReceiveCount=1 and VisibilityTimeout=0
    await asyncio.sleep(1)
    dlq_receive = await sqs.receive_message(QueueUrl=dlq_url, MaxNumberOfMessages=1, WaitTimeSeconds=2)
    assert 'Messages' in dlq_receive, "Message should have been redriven to the DLQ"
    assert dlq_receive['Messages'][0]['Body'] == "invalid_json_body"

@pytest.mark.asyncio
async def test_concurrent_processing_consistency(s3_setup, mock_inference):
    """
    6. Concurrent processing of the same image -> consistent parent and face records.
    """
    s3, bucket = s3_setup
    await s3.put_object(Bucket=bucket, Key="concurrent.jpg", Body=b"data")
    
    payload = json.dumps({"event_id": "evt-conc", "image_id": "img-conc", "image_url": f"s3://{bucket}/concurrent.jpg"})
    message = {"Body": payload, "ReceiptHandle": "receipt-conc"}
    
    sqs_mock = MagicMock()
    storage = S3StorageAdapter(max_size_bytes=100)
    
    # Run two identical processing tasks concurrently
    await asyncio.gather(
        process_single_message(sqs_mock, "queue_url", message, storage, mock_inference),
        process_single_message(sqs_mock, "queue_url", message, storage, mock_inference)
    )
    
    # Verify exact consistency
    engine = create_async_engine(config.postgres_dsn.unicode_string())
    async with AsyncSessionLocal(bind=engine) as session:
        result = await session.execute(text("SELECT COUNT(*) FROM event_faces WHERE event_id='evt-conc'"))
        count = result.scalar()
        assert count == 1
    await engine.dispose()
