import asyncio
import json
import logging
from contextlib import asynccontextmanager

from aiobotocore.session import get_session
from pydantic import BaseModel, HttpUrl, ValidationError
from sqlalchemy.ext.asyncio import create_async_engine, async_sessionmaker, AsyncSession
from sqlalchemy import text

from config import config
from inference import InferenceEngine
from storage import S3StorageAdapter

logger = logging.getLogger(__name__)

class IndexMessage(BaseModel):
    schema_version: str
    message_id: str
    event_id: str
    image_id: str
    storage_reference: str
    upload_timestamp: int

engine = create_async_engine(config.postgres_dsn.unicode_string(), pool_size=5, max_overflow=10)
AsyncSessionLocal = async_sessionmaker(engine, expire_on_commit=False)

# We inject the S3 adapter instead of a stub
storage = S3StorageAdapter(max_size_bytes=config.max_image_size_mb * 1024 * 1024)
inference = InferenceEngine()
# We do not call inference.initialize() here globally to avoid crashing 
# the test suite if weights/insightface are missing. It should be called 
# at the application startup lifecycle event.

async def process_single_message(msg_body: str, session: AsyncSession) -> None:
    # 1. Parse and validate
    try:
        payload = json.loads(msg_body)
    except json.JSONDecodeError as e:
        raise ValueError(f"Malformed JSON: {e}")

    try:
        event = IndexMessage.model_validate(payload)
    except ValidationError as e:
        raise ValueError(f"Invalid payload fields: {e}")

    if event.schema_version != "1.0":
        logger.warning(f"Unsupported schema version: {event.schema_version}")
        raise ValueError(f"Unsupported schema version: {event.schema_version}")

    # 2. Retrieve image
    image_bytes = await storage.download_image(event.storage_reference)

    # 3. Detect faces
    embeddings = await inference.extract_faces(image_bytes)

    # 4. Database transaction
    # We assume the caller provides a session and manages the commit/rollback
    # Upsert event_photos to lock row
    await session.execute(
        text("""
        INSERT INTO event_photos (event_id, image_id, image_url, taken_at)
        VALUES (:event_id, :image_id, :url, :taken_at)
        ON CONFLICT (event_id, image_id) DO UPDATE SET processed_at = NOW()
        """),
        {
            "event_id": event.event_id,
            "image_id": event.image_id,
            "url": event.storage_reference,
            "taken_at": event.upload_timestamp
        }
    )

    # Delete old faces to prevent ghosts on reprocessing
    await session.execute(
        text("DELETE FROM event_faces WHERE event_id = :event_id AND image_id = :image_id"),
        {"event_id": event.event_id, "image_id": event.image_id}
    )

    # Insert new faces
    for i, emb in enumerate(embeddings):
        emb_str = f"[{','.join(map(str, emb))}]"
        await session.execute(
            text("""
            INSERT INTO event_faces (event_id, image_id, face_index, embedding)
            VALUES (:event_id, :image_id, :face_index, :embedding)
            """),
            {
                "event_id": event.event_id,
                "image_id": event.image_id,
                "face_index": i,
                "embedding": emb_str
            }
        )

async def consume_queue(stop_event: asyncio.Event = None, wait_time: int = 20) -> None:
    session_factory = get_session()
    async with session_factory.create_client(
        'sqs',
        region_name=config.aws_region,
        endpoint_url=str(config.aws_endpoint_url) if config.aws_endpoint_url else None
    ) as sqs:
        queue_url = str(config.sqs_index_queue_url)
        while True:
            if stop_event and stop_event.is_set():
                break
            try:
                response = await sqs.receive_message(
                    QueueUrl=queue_url,
                    MaxNumberOfMessages=1,
                    WaitTimeSeconds=wait_time,
                    VisibilityTimeout=60
                )
                
                if 'Messages' in response:
                    for msg in response['Messages']:
                        receipt_handle = msg['ReceiptHandle']
                        msg_body = msg['Body']
                        
                        try:
                            # DB transaction bounds
                            async with AsyncSessionLocal() as db_session:
                                async with db_session.begin():
                                    await process_single_message(msg_body, db_session)
                                # Commit happens here implicitly if no exception
                                
                            # 5. Delete on success only AFTER commit
                            await sqs.delete_message(
                                QueueUrl=queue_url,
                                ReceiptHandle=receipt_handle
                            )
                        except ValueError as e:
                            logger.error(f"Message format error: {e}")
                            # SQS will retry until DLQ. We don't delete on validation failure 
                            # to allow manual inspection or schema upgrades.
                        except Exception as e:
                            logger.error(f"Processing error: {e}")
                            # Do not delete. Rollback happened automatically.
            except Exception as e:
                logger.error(f"SQS polling error: {e}")
                if stop_event and stop_event.is_set():
                    break
                await asyncio.sleep(1)
