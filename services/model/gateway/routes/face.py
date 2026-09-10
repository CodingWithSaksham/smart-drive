import base64
import json
import time

from fastapi.routing import APIRouter

from gateway.deps import EmbeddingStoreDep, ProducerDep
from gateway.validator.face import FaceRegistration
from shared.config import cfg

router = APIRouter(prefix="/faces")


@router.post("/register", status_code=202)
async def register_face(
    upload: FaceRegistration,
    *,
    producer: ProducerDep,
) -> dict[str, str]:
    """
    Register a user's face embedding.
    Called when a user uploads their profile photo during signup.

    The actual processing happens asynchronously via gRPC to the embedding service.
    This endpoint enqueues the work via Kafka for scalability.
    """
    data = await upload.photo.read()
    await producer.send(
        cfg.topic_face_register,
        key=upload.user_id.encode(),
        value=json.dumps(
            {
                "event": "face_register_request",
                "user_id": upload.user_id,
                "image_b64": base64.b64encode(data).decode(),
                "timestamp": int(time.time() * 1000),
            }
        ).encode(),
    )

    return {
        "status": "queued",
        "user_id": upload.user_id,
        "message": "Face registration in progress",
    }


@router.delete("/{user_id}", status_code=204)
async def delete_face(
    user_id: str,
    *,
    embedding_store: EmbeddingStoreDep,
    producer: ProducerDep,
) -> None:
    """Remove a user's face embedding (GDPR compliance).

    Idempotent: the face_deleted tombstone is always broadcast — even when
    no embedding exists yet — so workers cancel any queued registration
    for this user. Both events share the user_id Kafka key, so a worker
    honoring the tombstone converges to deleted regardless of latency.

    The tombstone goes out before the embedding is touched: a Kafka outage
    then leaves state untouched and the client's retry reruns cleanly,
    while a delete-first crash could lose the tombstone and let a queued
    registration recreate the embedding.
    """
    await producer.send(
        cfg.topic_face_register,
        key=user_id.encode(),
        value=json.dumps({"event": "face_deleted", "user_id": user_id}).encode(),
    )

    # ponytail: no durable outbox — a failed send 500s before any state
    # changes, and the idempotent DELETE makes caller retry converge. Add
    # an outbox relay when the tombstone consumer exists and requires it.
    await embedding_store.delete_embedding(user_id)
