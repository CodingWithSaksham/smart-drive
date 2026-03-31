"""
embedding/server.py

gRPC EmbeddingService — handles user face registration.
Called when a user uploads their profile photo.

Architecture:
  - Single process, async gRPC server
  - Face detection/encoding runs in ProcessPoolExecutor (CPU-bound, bypasses GIL)
  - Embeddings persisted in Redis
  - Also publishes to Kafka so other services can react
"""

from __future__ import annotations

import asyncio
from concurrent.futures import ProcessPoolExecutor
import json
import logging
import os
import sys
import time
from types import SimpleNamespace
from typing import Any

from aiokafka import AIOKafkaProducer
import grpc
import redis.asyncio as aioredis

sys.path.insert(0, os.path.dirname(os.path.dirname(__file__)))

from shared.config import cfg
from shared.face_model import decode_image, load_model, resize_if_needed
from shared.store import EmbeddingStore

# These are generated from face.proto via grpc_tools
# from proto import face_pb2, face_pb2_grpc

logging.basicConfig(level=cfg.log_level)
logger = logging.getLogger("embedding.server")


def _extract_embedding_in_process(image_bytes: bytes, model_name: str) -> dict:
    """
    Runs in a worker process.
    Returns dict: {success, embedding, face_count, error}
    """
    try:
        model = load_model(model_name)
        img = decode_image(image_bytes)
        img = resize_if_needed(img, max_px=1920)
        faces = model.get_embeddings(img)

        if not faces:
            return {
                "success": False,
                "embedding": None,
                "face_count": 0,
                "error": "no_face_detected",
            }
        if len(faces) > 1:
            # Use the largest face (closest to camera) for profile photos
            faces.sort(
                key=lambda f: (f.bbox[2] - f.bbox[0]) * (f.bbox[1] - f.bbox[3]),
                reverse=True,
            )

        best = faces[0]
        return {
            "success": True,
            "embedding": best.embedding.tolist(),
            "face_count": len(faces),
            "error": "",
        }
    except Exception as e:
        return {"success": False, "embedding": None, "face_count": 0, "error": str(e)}


#  gRPC Service Implementation


class EmbeddingServicer:
    """
    Implements EmbeddingService from face.proto.
    (Works as a standalone servicer — wire into grpc.aio.server below)
    """

    def __init__(
        self,
        embedding_store: EmbeddingStore,
        executor: ProcessPoolExecutor,
        producer: AIOKafkaProducer,
    ) -> None:
        self._store = embedding_store
        self._executor = executor
        self._producer = producer

    async def register_face(self, request, context) -> SimpleNamespace | None:
        """Register or update a user's face embedding."""
        return await self._register(request, context)

    async def update_face(self, request, context) -> SimpleNamespace | None:
        """Alias — same logic as register."""
        return await self._register(request, context)

    async def _register(self, request, context) -> SimpleNamespace | None:
        user_id = request.user_id
        if not user_id or not request.image_data:
            await context.abort(grpc.StatusCode.INVALID_ARGUMENT, "user_id and image_data required")
            return

        logger.info("Registering face for user %s", user_id)
        loop = asyncio.get_event_loop()

        # Run CPU-bound embedding extraction in worker process
        result = await loop.run_in_executor(
            self._executor,
            _extract_embedding_in_process,
            bytes(request.image_data),
            cfg.face_model,
        )

        if not result["success"]:
            logger.warning("Face registration failed for %s: %s", user_id, result["error"])
            # Return proto response stub (replace with actual proto class)
            return _make_register_response(
                success=False,
                user_id=user_id,
                face_count=0,
                error=result["error"],
            )

        import numpy as np

        embedding = np.array(result["embedding"], dtype=np.float32)
        await self._store.save_embedding(
            user_id=user_id,
            embedding=embedding,
            model_version=cfg.face_model,
        )

        # Publish to Kafka so query nodes can update their local embedding cache
        await self._producer.send(
            cfg.topic_face_register,
            key=user_id.encode(),
            value=json.dumps(
                {
                    "event": "face_registered",
                    "user_id": user_id,
                    "timestamp": int(time.time() * 1000),
                }
            ).encode(),
        )

        logger.info(
            "Face registered for user %s (faces_detected=%d)",
            user_id,
            result["face_count"],
        )
        return _make_register_response(
            success=True,
            user_id=user_id,
            face_count=result["face_count"],
            error="",
        )

    async def delete_face(self, request, context) -> SimpleNamespace:
        success = await self._store.delete_embedding(request.user_id)
        await self._producer.send(
            cfg.topic_face_register,
            key=request.user_id.encode(),
            value=json.dumps(
                {
                    "event": "face_deleted",
                    "user_id": request.user_id,
                }
            ).encode(),
        )
        return _make_delete_response(success=success, error="" if success else "not_found")

    async def health(self, request, context) -> SimpleNamespace:
        return _make_health_response(healthy=True, version="1.0.0", message="ok")


def _make_register_response(**kwargs: Any) -> SimpleNamespace:
    return SimpleNamespace(**kwargs)


def _make_delete_response(**kwargs: Any) -> SimpleNamespace:
    return SimpleNamespace(**kwargs)


def _make_health_response(**kwargs: Any) -> SimpleNamespace:
    return SimpleNamespace(**kwargs)


async def serve() -> None:
    redis_client = aioredis.from_url(cfg.redis_url, decode_responses=False)
    store = EmbeddingStore(redis_client)

    worker_count = cfg.worker_processes or os.cpu_count()
    executor = ProcessPoolExecutor(max_workers=worker_count)

    producer = AIOKafkaProducer(
        bootstrap_servers=cfg.kafka_brokers,
        compression_type="lz4",
        acks="all",
        enable_idempotence=True,
    )
    await producer.start()

    EmbeddingServicer(store, executor, producer)

    # Wire into gRPC server
    # (Uncomment after proto generation)
    # server = grpc.aio.server(
    #     options=[
    #         ("grpc.max_receive_message_length", 50 * 1024 * 1024),  # 50MB
    #         ("grpc.keepalive_time_ms", 30_000),
    #     ]
    # )
    # face_pb2_grpc.add_EmbeddingServiceServicer_to_server(servicer, server)
    # server.add_insecure_port(f"[::]:{cfg.embedding_grpc_port}")
    # await server.start()

    logger.info("EmbeddingService gRPC listening on :%d", cfg.embedding_grpc_port)

    try:
        await asyncio.get_event_loop().create_future()  # run forever
    finally:
        await producer.stop()
        executor.shutdown(wait=False)
        await redis_client.close()


if __name__ == "__main__":
    asyncio.run(serve())
