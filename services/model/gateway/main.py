"""
gateway/main.py

FastAPI REST gateway — translates HTTP requests from the Go backend
into gRPC calls to the CV microservices.

Endpoints:
  POST /faces/register          → EmbeddingService.register_face
  DELETE /faces/{user_id}       → EmbeddingService.DeleteFace
  POST /events/{event_id}/index → Publishes to Kafka (triggers indexing)
  GET  /events/{event_id}/status → QueryService.event_index_status
  GET  /events/{event_id}/filter → QueryService.Filter* (person/time/combined)

The Go backend also talks directly to the gRPC query service for
streaming results in production — this gateway is for ops/management calls.
"""

from __future__ import annotations

from contextlib import asynccontextmanager
import json
import logging
import os
import sys
import time
from typing import TYPE_CHECKING

from aiokafka import AIOKafkaProducer
from fastapi import FastAPI, File, Form, HTTPException, Query, UploadFile
from fastapi.responses import JSONResponse
from redis.asyncio import from_url
import uvicorn

from shared.config import cfg
from shared.store import EmbeddingStore, IndexStatusStore

if TYPE_CHECKING:
    from collections.abc import AsyncGenerator

    from redis.asyncio import Redis

sys.path.insert(0, os.path.dirname(os.path.dirname(__file__)))


logging.basicConfig(level=cfg.log_level)
logger = logging.getLogger("gateway")

redis_client: Redis
producer: AIOKafkaProducer
embedding_store: EmbeddingStore
status_store: IndexStatusStore


async def startup() -> None:
    global redis_client, producer, embedding_store, status_store

    redis_client = from_url(cfg.redis_url, decode_responses=False)
    embedding_store = EmbeddingStore(redis_client)
    status_store = IndexStatusStore(redis_client)

    producer = AIOKafkaProducer(
        bootstrap_servers=cfg.kafka_brokers,
        compression_type="lz4",
        acks="all",
        enable_idempotence=True,
    )
    await producer.start()
    logger.info("Gateway ready")


async def shutdown() -> None:
    if producer:
        await producer.stop()
    if redis_client:
        await redis_client.close()


@asynccontextmanager
async def lifespan(app: FastAPI) -> AsyncGenerator:
    await startup()

    yield
    await shutdown()


app = FastAPI(
    title="SmartDrive CV Gateway",
    description="REST interface to the CV microservice cluster",
    version="1.0.0",
    lifespan=lifespan,
)


@app.post("/faces/register")
async def register_face(
    user_id: str = Form(...),
    photo: UploadFile = File(...),
) -> dict[str, str]:
    """
    Register a user's face embedding.
    Called when a user uploads their profile photo during signup.

    The actual processing happens asynchronously via gRPC to the embedding service.
    This endpoint enqueues the work via Kafka for scalability.
    """
    if not user_id:
        raise HTTPException(400, "user_id is required")

    image_bytes = await photo.read()
    if len(image_bytes) == 0:
        raise HTTPException(400, "Empty image file")
    if len(image_bytes) > cfg.max_image_size_mb * 1024 * 1024:
        raise HTTPException(413, f"Image too large (max {cfg.max_image_size_mb}MB)")

    # Publish to Kafka — embedding service picks it up
    # For sync UX we could do direct gRPC here instead

    await producer.send(
        cfg.topic_face_register,
        key=user_id.encode(),
        value=json.dumps(
            {
                "event": "face_register_request",
                "user_id": user_id,
                "image_b64": __import__("base64").b64encode(image_bytes).decode(),
                "timestamp": int(time.time() * 1000),
            }
        ).encode(),
    )

    return {
        "status": "queued",
        "user_id": user_id,
        "message": "Face registration in progress",
    }


@app.delete("/faces/{user_id}")
async def delete_face(user_id: str) -> dict[str, str]:
    """Remove a user's face embedding (GDPR compliance)."""
    deleted = await embedding_store.delete_embedding(user_id)
    if not deleted:
        raise HTTPException(404, f"No embedding found for user {user_id}")

    await producer.send(
        cfg.topic_face_register,
        key=user_id.encode(),
        value=json.dumps({"event": "face_deleted", "user_id": user_id}).encode(),
    )
    return {"status": "deleted", "user_id": user_id}


@app.post("/events/{event_id}/index")
async def submit_images_for_indexing(
    event_id: str,
    payload: dict,  # { "images": [{"image_id": "...", "image_url": "..."}] }
) -> dict[str, str | int]:
    """
    Submit event images for face indexing.
    Called by Go backend after images are uploaded to storage.

    Body:
      {
        "images": [
          {"image_id": "img_abc", "image_url": "https://cdn.../img_abc.jpg"},
          ...
        ]
      }
    """
    images = payload.get("images", [])
    if not images:
        raise HTTPException(400, "images array is required")
    if len(images) > 10_000:
        raise HTTPException(400, "Max 10,000 images per batch")

    # Initialize status tracking
    await status_store.init_event(event_id, total_images=len(images))

    # Publish each image as a Kafka message
    # Kafka handles fan-out to indexer workers
    futures = []
    for img in images:
        msg = {
            "event_id": event_id,
            "image_id": img["image_id"],
            "image_url": img["image_url"],
        }
        fut = await producer.send(
            cfg.topic_image_index,
            key=event_id.encode(),  # partition by event_id
            value=json.dumps(msg).encode(),
        )
        futures.append(fut)

    logger.info("Submitted %d images for event %s indexing", len(images), event_id)
    return {
        "status": "submitted",
        "event_id": event_id,
        "image_count": len(images),
        "message": "Indexing in progress. Poll /events/{event_id}/status for progress.",
    }


@app.get("/events/{event_id}/status")
async def get_event_status(event_id: str) -> dict:
    """Get indexing progress for an event."""
    status = await status_store.get_status(event_id)
    if not status:
        raise HTTPException(404, f"No indexing job found for event {event_id}")
    return status


@app.get("/events/{event_id}/filter")
async def filter_event_images(
    event_id: str,
    user_id: str | None = Query(None, description="Filter by person (face match)"),
    start_ts: int | None = Query(None, description="Start timestamp (unix ms)"),
    end_ts: int | None = Query(None, description="End timestamp (unix ms)"),
    min_confidence: float = Query(0.45, ge=0.0, le=1.0),
    limit: int = Query(100, ge=1, le=10_000),
) -> JSONResponse:
    """
    Filter event images by person and/or timestamp.

    Query params:
      user_id       → filter by face match
      start_ts      → timestamp range start (unix ms)
      end_ts        → timestamp range end (unix ms)
      min_confidence → minimum face match confidence (0-1)
      limit          → max results

    Returns list of matched images with confidence scores and timestamps.

    NOTE: For production, Go backend should use gRPC streaming directly
    to the QueryService for lower latency and backpressure handling.
    """
    if not user_id and not (start_ts or end_ts):
        raise HTTPException(400, "Provide user_id, start_ts/end_ts, or both")

    # This is a REST proxy — in production Go calls gRPC directly
    # Here we return a redirect hint
    return JSONResponse(
        status_code=501,
        content={
            "message": "Use gRPC QueryService directly for filtering in production",
            "grpc_endpoint": f"query-service:{cfg.query_grpc_port}",
            "method": "filter_combined"
            if user_id and start_ts
            else ("filter_by_person" if user_id else "filter_by_timestamp"),
        },
    )


@app.get("/health")
async def health() -> dict[str, str | bool]:
    try:
        await redis_client.ping()  # pyright: ignore[reportGeneralTypeIssues]
        redis_ok = True
    except Exception:
        redis_ok = False

    return {
        "healthy": redis_ok,
        "redis": "ok" if redis_ok else "error",
        "version": "1.0.0",
    }


if __name__ == "__main__":
    uvicorn.run(
        "main:app",
        host=cfg.gateway_host,
        port=cfg.gateway_port,
        workers=1,
        loop="uvloop",
        log_level=cfg.log_level.lower(),
    )
