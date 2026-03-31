"""
query/server.py

gRPC QueryService — handles real-time queries from the Go backend.

Supports:
  - filter_by_person:    nearest-neighbor search over event FAISS index
  - filter_by_timestamp: metadata scan by time range
  - filter_combined:    both, intersected
  - event_index_status:  progress tracking

Streaming responses — Go backend can start displaying results immediately.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import sys
from typing import TYPE_CHECKING, Any

import grpc
import redis.asyncio as aioredis

from shared.config import cfg
from shared.faiss_index import FaissIndexRegistry
from shared.store import EmbeddingStore, ImageMetaStore, IndexStatusStore

sys.path.insert(0, os.path.dirname(os.path.dirname(__file__)))

if TYPE_CHECKING:
    from collections.abc import AsyncGenerator

logging.basicConfig(level=cfg.log_level)
logger = logging.getLogger("query.server")


class QueryServicer:
    """Implements QueryService from face.proto."""

    def __init__(
        self,
        faiss_registry: FaissIndexRegistry,
        embedding_store: EmbeddingStore,
        image_meta_store: ImageMetaStore,
        status_store: IndexStatusStore,
    ) -> None:
        self._faiss = faiss_registry
        self._embeddings = embedding_store
        self._meta = image_meta_store
        self._status = status_store

    # ── filter_by_person ────────────────────────────────────────────────────────

    async def filter_by_person(self, request, context) -> AsyncGenerator:
        """
        Stream ImageMatch results for images containing a specific user's face.
        """
        event_id = request.event_id
        user_id = request.user_id
        min_conf = request.min_confidence or cfg.face_tolerance
        limit = request.limit or 0

        # Get user's embedding
        embedding = await self._embeddings.get_embedding(user_id)
        if embedding is None:
            await context.abort(
                grpc.StatusCode.NOT_FOUND,
                f"No embedding found for user {user_id}. Register face first.",
            )
            return

        # Get FAISS index for this event
        idx = await self._faiss.get(event_id)
        if idx.size == 0:
            logger.info("Event %s has empty index", event_id)
            return

        # Search — returns (image_id, score) sorted by score desc
        matches = await idx.search(
            query=embedding,
            k=min(10_000, idx.size),
            min_score=min_conf,
        )

        # Deduplicate images (multiple faces per image)
        seen: dict[str, float] = {}
        for image_id, score in matches:
            if image_id not in seen or seen[image_id] < score:
                seen[image_id] = score

        sorted_matches = sorted(seen.items(), key=lambda x: x[1], reverse=True)
        if limit:
            sorted_matches = sorted_matches[:limit]

        # Stream results
        count = 0
        for image_id, score in sorted_matches:
            meta = await self._meta.get(event_id, image_id)
            image_url = meta["image_url"] if meta else ""
            taken_at = meta["taken_at"] if meta else 0

            yield _make_image_match(
                image_id=image_id,
                image_url=image_url,
                confidence=score,
                taken_at=taken_at,
                event_id=event_id,
            )
            count += 1

        logger.info(
            "filter_by_person event=%s user=%s → %d results",
            event_id,
            user_id,
            count,
        )

    async def filter_by_timestamp(self, request, context) -> AsyncGenerator:
        """Stream ImageMatch for all images within a time window."""
        event_id = request.event_id
        start_ts = request.start_ts
        end_ts = request.end_ts
        limit = request.limit or 0

        idx = await self._faiss.get(event_id)
        results = await idx.filter_by_timestamp(start_ts=start_ts, end_ts=end_ts)

        if limit:
            results = results[:limit]

        count = 0
        for image_id, taken_at in results:
            meta = await self._meta.get(event_id, image_id)
            image_url = meta["image_url"] if meta else ""
            yield _make_image_match(
                image_id=image_id,
                image_url=image_url,
                confidence=1.0,
                taken_at=taken_at,
                event_id=event_id,
            )
            count += 1

        logger.info("filter_by_timestamp event=%s → %d results", event_id, count)

    async def filter_combined(self, request, context) -> Any:
        """Face match AND timestamp filter — intersected."""
        event_id = request.event_id
        user_id = request.user_id
        start_ts = request.start_ts
        end_ts = request.end_ts
        min_conf = request.min_confidence or cfg.face_tolerance
        limit = request.limit or 0

        embedding = await self._embeddings.get_embedding(user_id)
        if embedding is None:
            await context.abort(grpc.StatusCode.NOT_FOUND, f"No embedding for user {user_id}")
            return

        idx = await self._faiss.get(event_id)
        if idx.size == 0:
            return

        # Search with timestamp filter
        matches = await idx.search_with_timestamp(
            query=embedding,
            k=min(10_000, idx.size),
            min_score=min_conf,
            start_ts=start_ts,
            end_ts=end_ts,
        )

        # Deduplicate + sort
        seen: dict[str, tuple[float, int]] = {}
        for image_id, score, taken_at in matches:
            if image_id not in seen or seen[image_id][0] < score:
                seen[image_id] = (score, taken_at)

        sorted_matches = sorted(seen.items(), key=lambda x: x[1][0], reverse=True)
        if limit:
            sorted_matches = sorted_matches[:limit]

        count = 0
        for image_id, (score, taken_at) in sorted_matches:
            meta = await self._meta.get(event_id, image_id)
            image_url = meta["image_url"] if meta else ""
            yield _make_image_match(
                image_id=image_id,
                image_url=image_url,
                confidence=score,
                taken_at=taken_at,
                event_id=event_id,
            )
            count += 1

        logger.info("filter_combined event=%s user=%s → %d results", event_id, user_id, count)

    async def event_index_status(self, request, context) -> Any:
        status = await self._status.get_status(request.event_id)
        if not status:
            await context.abort(grpc.StatusCode.NOT_FOUND, "Event not found")
            return

        return _make_status_response(**status)

    async def health(self, request, context) -> Any:
        return _make_health_response(healthy=True, version="1.0.0", message="ok")


#  Response stubs (replace with actual protobuf classes after proto compilation)


def _make_image_match(**kwargs: Any) -> Any:
    return type("ImageMatch", (), kwargs)()


def _make_status_response(**kwargs: Any) -> Any:
    return type("StatusResponse", (), kwargs)()


def _make_health_response(**kwargs: Any) -> Any:
    return type("healthResponse", (), kwargs)()


#  Kafka consumer: handles face_register events to keep embedding cache warm


async def _watch_face_events(embedding_store: EmbeddingStore) -> None:
    """
    Listen for face_registered / face_deleted events.
    Currently just logs — extend to invalidate local caches if added later.
    """
    from aiokafka import AIOKafkaConsumer

    consumer = AIOKafkaConsumer(
        cfg.topic_face_register,
        bootstrap_servers=cfg.kafka_brokers,
        group_id=f"{cfg.kafka_group_id}-query-{os.getpid()}",
        auto_offset_reset="latest",
    )
    await consumer.start()
    try:
        async for msg in consumer:
            payload = json.loads(msg.value)
            logger.info("Face event: %s user=%s", payload.get("event"), payload.get("user_id"))
    finally:
        await consumer.stop()


async def serve() -> None:
    redis_client = aioredis.from_url(cfg.redis_url, decode_responses=False)

    faiss_registry = FaissIndexRegistry(
        redis_client=redis_client,
        max_cached=int(os.getenv("FAISS_CACHE_SIZE", "32")),
        dim=cfg.embedding_dim,
    )
    embedding_store = EmbeddingStore(redis_client)
    image_meta_store = ImageMetaStore(redis_client)
    status_store = IndexStatusStore(redis_client)

    QueryServicer(
        faiss_registry=faiss_registry,
        embedding_store=embedding_store,
        image_meta_store=image_meta_store,
        status_store=status_store,
    )

    # Wire into gRPC server
    # server = grpc.aio.server(
    #     options=[
    #         ("grpc.max_send_message_length", 50 * 1024 * 1024),
    #         ("grpc.keepalive_time_ms", 30_000),
    #         ("grpc.http2.max_ping_strikes", 0),
    #     ]
    # )
    # face_pb2_grpc.add_QueryServiceServicer_to_server(servicer, server)
    # server.add_insecure_port(f"[::]:{cfg.query_grpc_port}")
    # await server.start()

    logger.info("QueryService gRPC listening on :%d", cfg.query_grpc_port)

    # Background: watch face registration events
    # _ = asyncio.create_task(_watch_face_events(embedding_store))

    try:
        await asyncio.get_event_loop().create_future()
    finally:
        await redis_client.close()


if __name__ == "__main__":
    asyncio.run(serve())
