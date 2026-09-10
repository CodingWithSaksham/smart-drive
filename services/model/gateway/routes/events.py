import asyncio
import json
from logging import getLogger

from fastapi import HTTPException
from fastapi.routing import APIRouter

from gateway.deps import ProducerDep, StatusStoreDep
from gateway.validator.events import EventIndexRequest
from shared.config import cfg

router = APIRouter(prefix="/events")

logger = getLogger(__name__)


@router.post("/{event_id}/index", status_code=202)
async def submit_images_for_indexing(
    event_id: str,
    payload: EventIndexRequest,
    *,
    status_store: StatusStoreDep,
    producer: ProducerDep,
) -> dict[str, str | int]:
    """
    Submit event images for face indexing.
    Called by Go backend after images are uploaded to storage.
    """
    images = payload.images

    # Initialize status tracking
    await status_store.init_event(event_id, total_images=len(images))

    # Publish each image as a Kafka message
    # Kafka handles fan-out to indexer workers
    await asyncio.gather(
        *[
            producer.send(
                cfg.topic_image_index,
                key=event_id.encode(),
                value=json.dumps(img.model_dump()).encode(),
            )
            for img in images
        ]
    )

    logger.info("Submitted %d images for event %s indexing", len(images), event_id)
    return {
        "status": "submitted",
        "event_id": event_id,
        "image_count": len(images),
        "message": "Indexing in progress",
    }


@router.get("/{event_id}/status")
async def get_event_status(event_id: str, *, status_store: StatusStoreDep) -> dict:
    """Get indexing progress for an event."""
    status = await status_store.get_status(event_id)
    if not status:
        raise HTTPException(404, f"No indexing job found for event {event_id}")
    return status
