"""
shared/store.py

Redis-backed storage for:
  - User face embeddings (key: embedding:{user_id})
  - Event index status  (key: status:{event_id})
  - Image metadata      (key: img:{event_id}:{image_id})
"""

from __future__ import annotations

import json
import logging
import time
from typing import TYPE_CHECKING

import numpy as np

if TYPE_CHECKING:
    from redis.asyncio import Redis

logger = logging.getLogger(__name__)

EMBEDDING_KEY = "embedding:{user_id}"
STATUS_KEY = "status:{event_id}"
IMG_META_KEY = "img:{event_id}:{image_id}"


class EmbeddingStore:
    """Stores and retrieves user face embeddings from Redis."""

    def __init__(self, redis_client: Redis) -> None:
        self._r = redis_client

    async def save_embedding(
        self, user_id: str, embedding: np.ndarray, model_version: str = "v1"
    ) -> None:
        key = EMBEDDING_KEY.format(user_id=user_id)
        payload = {
            "user_id": user_id,
            "embedding": embedding.tolist(),
            "model_version": model_version,
            "created_at": int(time.time() * 1000),
        }
        await self._r.set(key, json.dumps(payload))
        logger.info("Saved embedding for user %s (dim=%d)", user_id, len(embedding))

    async def get_embedding(self, user_id: str) -> np.ndarray | None:
        key = EMBEDDING_KEY.format(user_id=user_id)
        raw = await self._r.get(key)
        if not raw:
            return None
        payload = json.loads(raw)
        return np.array(payload["embedding"], dtype=np.float32)

    async def delete_embedding(self, user_id: str) -> bool:
        key = EMBEDDING_KEY.format(user_id=user_id)
        deleted = await self._r.delete(key)
        return bool(deleted)

    async def embedding_exists(self, user_id: str) -> bool:
        key = EMBEDDING_KEY.format(user_id=user_id)
        return bool(await self._r.exists(key))


class IndexStatusStore:
    """Tracks event indexing progress."""

    def __init__(self, redis_client: Redis, ttl: int = 86_400 * 7) -> None:
        self._r = redis_client
        self._ttl = ttl

    async def init_event(self, event_id: str, total_images: int) -> None:
        key = STATUS_KEY.format(event_id=event_id)
        payload = {
            "event_id": event_id,
            "total_images": total_images,
            "indexed_images": 0,
            "failed_images": 0,
            "status": "indexing",
            "started_at": int(time.time() * 1000),
            "completed_at": 0,
        }
        await self._r.set(key, json.dumps(payload), ex=self._ttl)

    async def increment_indexed(self, event_id: str, count: int = 1) -> None:
        key = STATUS_KEY.format(event_id=event_id)
        raw = await self._r.get(key)
        if not raw:
            return
        payload = json.loads(raw)
        payload["indexed_images"] += count
        if payload["indexed_images"] >= payload["total_images"]:
            payload["status"] = "complete"
            payload["completed_at"] = int(time.time() * 1000)
        await self._r.set(key, json.dumps(payload), ex=self._ttl)

    async def increment_failed(self, event_id: str, count: int = 1) -> None:
        key = STATUS_KEY.format(event_id=event_id)
        raw = await self._r.get(key)
        if not raw:
            return
        payload = json.loads(raw)
        payload["failed_images"] += count
        await self._r.set(key, json.dumps(payload), ex=self._ttl)

    async def get_status(self, event_id: str) -> dict | None:
        key = STATUS_KEY.format(event_id=event_id)
        raw = await self._r.get(key)
        if not raw:
            return None
        return json.loads(raw)


class ImageMetaStore:
    """Stores per-image metadata (url, taken_at, faces) for fast retrieval."""

    def __init__(self, redis_client: Redis, ttl: int = 0) -> None:
        self._r = redis_client
        self._ttl = ttl

    async def save(
        self,
        event_id: str,
        image_id: str,
        image_url: str,
        taken_at: int = 0,
        face_count: int = 0,
    ) -> None:
        key = IMG_META_KEY.format(event_id=event_id, image_id=image_id)
        payload = {
            "image_id": image_id,
            "image_url": image_url,
            "event_id": event_id,
            "taken_at": taken_at,
            "face_count": face_count,
        }
        if self._ttl:
            await self._r.set(key, json.dumps(payload), ex=self._ttl)
        else:
            await self._r.set(key, json.dumps(payload))

    async def get(self, event_id: str, image_id: str) -> dict | None:
        key = IMG_META_KEY.format(event_id=event_id, image_id=image_id)
        raw = await self._r.get(key)
        if not raw:
            return None
        return json.loads(raw)
