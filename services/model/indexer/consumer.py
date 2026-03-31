"""
indexer/consumer.py

Kafka consumer that batch-processes uploaded event images.

Pipeline per message:
  1. Fetch image from URL (async, aiohttp)
  2. Extract EXIF timestamp (sync, in executor)
  3. Detect faces + generate embeddings (sync, ProcessPoolExecutor)
  4. Add embeddings to FAISS index for event (async)
  5. Persist FAISS to Redis (async, periodic)
  6. Update image metadata + event progress (async)
  7. Publish indexed event to output topic (async)

Throughput targets:
  - 50-200 images/sec per pod depending on hardware
  - Horizontal scaling: add pods, Kafka handles partition assignment

Kafka message schema (topic: sd.image.index):
  {
    "event_id":  "evt_abc123",
    "image_id":  "img_xyz789",
    "image_url": "https://cdn.smartdrive.app/events/...",
    "batch_id":  "batch_001",   // optional, for tracking
  }
"""

from __future__ import annotations

import asyncio
from concurrent.futures import ProcessPoolExecutor
from dataclasses import dataclass
import json
import logging
import os
import sys
import time
from typing import TYPE_CHECKING, Any

import aiohttp
from aiokafka import AIOKafkaConsumer, AIOKafkaProducer
import numpy as np
import redis.asyncio as aioredis

sys.path.insert(0, os.path.dirname(os.path.dirname(__file__)))

from shared.config import cfg
from shared.exif import extract_taken_at
from shared.face_model import decode_image, load_model, resize_if_needed
from shared.faiss_index import FaissIndexRegistry
from shared.store import ImageMetaStore, IndexStatusStore

if TYPE_CHECKING:
    from collections.abc import AsyncGenerator, Generator

logging.basicConfig(level=cfg.log_level)
logger = logging.getLogger("indexer.consumer")


def _process_image_batch_in_worker(
    items: list[tuple[bytes, str, str]],  # (image_bytes, image_id, event_id)
    model_name: str,
) -> list[dict]:
    """
    Runs in a worker process (no asyncio here).
    Returns list of result dicts, one per input item.
    """
    model = load_model(model_name)
    results = []

    for image_bytes, image_id, event_id in items:
        try:
            # Decode + resize
            img = decode_image(image_bytes)
            img = resize_if_needed(img, max_px=1920)

            # Extract EXIF timestamp
            taken_at = extract_taken_at(image_bytes)

            # Detect faces + extract embeddings
            faces = model.get_embeddings(img)
            embeddings = [f.embedding.tolist() for f in faces]

            results.append(
                {
                    "image_id": image_id,
                    "event_id": event_id,
                    "success": True,
                    "embeddings": embeddings,
                    "face_count": len(faces),
                    "taken_at": taken_at,
                    "error": "",
                }
            )
        except Exception as e:
            results.append(
                {
                    "image_id": image_id,
                    "event_id": event_id,
                    "success": False,
                    "embeddings": [],
                    "face_count": 0,
                    "taken_at": 0,
                    "error": str(e),
                }
            )

    return results


@dataclass
class FetchResult:
    image_id: str
    event_id: str
    image_url: str
    data: bytes | None
    error: str = ""

    @property
    def ok(self) -> bool:
        return self.data is not None


class ImageFetcher:
    def __init__(self, concurrency: int = 32, timeout: int = 30) -> None:
        self._sem = asyncio.Semaphore(concurrency)
        self._timeout = aiohttp.ClientTimeout(total=timeout)
        self._session: aiohttp.ClientSession | None = None
        self._max_size = cfg.max_image_size_mb * 1024 * 1024

    async def start(self) -> None:
        self._session = aiohttp.ClientSession(
            timeout=self._timeout,
            connector=aiohttp.TCPConnector(limit=64, ttl_dns_cache=300),
        )

    async def stop(self) -> None:
        if self._session:
            await self._session.close()

    async def fetch_batch(self, items: list[dict]) -> list[FetchResult]:
        tasks = [self._fetch_one(item) for item in items]
        return await asyncio.gather(*tasks, return_exceptions=False)

    async def _fetch_one(self, item: dict) -> FetchResult:
        async with self._sem:
            try:
                assert self._session is not None, (
                    "ImageFetcher's session variable is None!, please call start() first"
                )
                async with self._session.get(item["image_url"]) as resp:
                    if resp.status != 200:
                        return FetchResult(
                            image_id=item["image_id"],
                            event_id=item["event_id"],
                            image_url=item["image_url"],
                            data=None,
                            error=f"HTTP {resp.status}",
                        )
                    # Stream to check size
                    chunks = []
                    total = 0
                    async for chunk in resp.content.iter_chunked(65536):
                        total += len(chunk)
                        if total > self._max_size:
                            return FetchResult(
                                image_id=item["image_id"],
                                event_id=item["event_id"],
                                image_url=item["image_url"],
                                data=None,
                                error="image_too_large",
                            )
                        chunks.append(chunk)
                    return FetchResult(
                        image_id=item["image_id"],
                        event_id=item["event_id"],
                        image_url=item["image_url"],
                        data=b"".join(chunks),
                    )
            except TimeoutError:
                return FetchResult(
                    image_id=item["image_id"],
                    event_id=item["event_id"],
                    image_url=item["image_url"],
                    data=None,
                    error="timeout",
                )
            except Exception as e:
                return FetchResult(
                    image_id=item["image_id"],
                    event_id=item["event_id"],
                    image_url=item["image_url"],
                    data=None,
                    error=str(e),
                )


class ImageIndexer:
    """
    Kafka consumer → face detection pipeline.

    Batch processing:
      1. Drain Kafka topic into buffer (up to batch_size messages or timeout)
      2. Fetch all images concurrently (aiohttp)
      3. Submit batches to ProcessPoolExecutor for face detection
      4. Update FAISS indices + Redis metadata
      5. Publish results + commit offsets
    """

    PERSIST_EVERY_N = 50  # persist FAISS index every N indexed images
    BATCH_TIMEOUT = 2.0  # seconds to wait for a full batch

    def __init__(
        self,
        consumer: AIOKafkaConsumer,
        producer: AIOKafkaProducer,
        faiss_registry: FaissIndexRegistry,
        status_store: IndexStatusStore,
        image_meta_store: ImageMetaStore,
        fetcher: ImageFetcher,
        executor: ProcessPoolExecutor,
    ) -> None:
        self._consumer = consumer
        self._producer = producer
        self._faiss = faiss_registry
        self._status = status_store
        self._meta = image_meta_store
        self._fetcher = fetcher
        self._executor = executor

        # Count indexed per event for periodic FAISS persist
        self._indexed_since_persist: dict[str, int] = {}

    async def run(self) -> None:
        logger.info("Indexer starting — consuming from %s", cfg.topic_image_index)
        async for message_batch in self._drain_batches():
            await self._process_batch(message_batch)

    async def _drain_batches(self) -> AsyncGenerator[list[dict[str, Any]], None]:
        """Yield batches of messages, collecting up to batch_size or timeout."""
        buffer: list[dict] = []
        deadline = time.monotonic() + self.BATCH_TIMEOUT

        async for msg in self._consumer:
            if msg is None:
                continue

            try:
                payload = json.loads(msg.value)
                payload["_offset"] = msg.offset
                payload["_partition"] = msg.partition
                buffer.append(payload)
            except Exception as e:
                logger.error("Failed to decode Kafka message: %s", e)
                continue

            now = time.monotonic()
            if len(buffer) >= cfg.batch_size or now >= deadline:
                yield buffer
                buffer = []
                deadline = now + self.BATCH_TIMEOUT

        if buffer:
            yield buffer

    async def _process_batch(self, messages: list[dict]) -> None:
        if not messages:
            return

        logger.info("Processing batch of %d messages", len(messages))
        t0 = time.monotonic()

        fetch_results = await self._fetcher.fetch_batch(messages)
        ok_fetches, failed_fetches = self._split_fetch_results(fetch_results)

        await self._handle_failed_fetches(failed_fetches)

        if not ok_fetches:
            await self._consumer.commit()
            return

        detection_results = await self._run_detection(ok_fetches)
        await self._handle_detection_results(ok_fetches, detection_results)

        await self._consumer.commit()
        self._log_batch_stats(messages, t0)

    def _split_fetch_results(
        self, fetch_results: list[FetchResult]
    ) -> tuple[list[FetchResult], list[FetchResult]]:
        ok = [r for r in fetch_results if r.ok]
        failed = [r for r in fetch_results if not r.ok]
        return ok, failed

    async def _handle_failed_fetches(self, failed_fetches: list[FetchResult]) -> None:
        for r in failed_fetches:
            logger.warning("Fetch failed image=%s error=%s", r.image_id, r.error)
            await self._status.increment_failed(r.event_id)
            await self._publish_failed(r.event_id, r.image_id, r.error)

    def _create_sub_batches(self, ok_fetches: list[FetchResult]) -> Generator[list[tuple]]:
        worker_count = cfg.worker_processes or os.cpu_count() or 4
        batch_size = max(1, len(ok_fetches) // worker_count)

        items = [(r.data, r.image_id, r.event_id) for r in ok_fetches if r.data is not None]

        return _chunk(items, batch_size)

    async def _handle_detection_results(
        self,
        ok_fetches: list[FetchResult],
        detection_results: list[dict],
    ) -> None:
        url_map = {r.image_id: r.image_url for r in ok_fetches}
        grouped = self._group_by_event(detection_results)

        for event_id, results in grouped.items():
            await self._process_event_results(event_id, results, url_map)

    def _group_by_event(self, results: list[dict]) -> dict[str, list[dict]]:
        grouped: dict[str, list[dict]] = {}
        for r in results:
            grouped.setdefault(r["event_id"], []).append(r)
        return grouped

    async def _process_event_results(
        self,
        event_id: str,
        results: list[dict],
        url_map: dict[str, str],
    ) -> None:
        idx = await self._faiss.get(event_id)

        embeddings, image_ids, taken_ats = [], [], []
        success_count, fail_count = 0, 0

        for res in results:
            if not res["success"]:
                fail_count += 1
                await self._publish_failed(event_id, res["image_id"], res["error"])
                continue

            await self._meta.save(
                event_id=event_id,
                image_id=res["image_id"],
                image_url=url_map.get(res["image_id"], ""),
                taken_at=res["taken_at"],
                face_count=res["face_count"],
            )

            for emb_list in res["embeddings"]:
                embeddings.append(np.array(emb_list, dtype=np.float32))
                image_ids.append(res["image_id"])
                taken_ats.append(res["taken_at"])

            success_count += 1
            await self._publish_indexed(
                event_id=event_id,
                image_id=res["image_id"],
                image_url=url_map.get(res["image_id"], ""),
                taken_at=res["taken_at"],
                face_count=res["face_count"],
            )

        if embeddings:
            await idx.add_batch(embeddings, image_ids, taken_ats)

        await self._update_counters(event_id, success_count, fail_count)
        await self._maybe_persist_index(event_id, success_count)

    async def _update_counters(self, event_id: str, success: int, fail: int) -> None:
        if success:
            await self._status.increment_indexed(event_id, success)
        if fail:
            await self._status.increment_failed(event_id, fail)

    async def _maybe_persist_index(self, event_id: str, success_count: int) -> None:
        self._indexed_since_persist[event_id] = (
            self._indexed_since_persist.get(event_id, 0) + success_count
        )

        if self._indexed_since_persist[event_id] >= self.PERSIST_EVERY_N:
            await self._faiss.persist(event_id)
            self._indexed_since_persist[event_id] = 0

    def _log_batch_stats(self, messages: list[dict], t0: float) -> None:
        elapsed = time.monotonic() - t0
        logger.info(
            "Batch complete: %d images in %.2fs (%.1f img/s)",
            len(messages),
            elapsed,
            len(messages) / elapsed,
        )

    async def _run_detection(self, ok_fetches: list[FetchResult]) -> list[dict]:
        sub_batches = self._create_sub_batches(ok_fetches)

        loop = asyncio.get_event_loop()
        futures = [
            loop.run_in_executor(
                self._executor,
                _process_image_batch_in_worker,
                sub_batch,
                cfg.face_model,
            )
            for sub_batch in sub_batches
        ]

        nested_results = await asyncio.gather(*futures)
        return [r for batch in nested_results for r in batch]

    async def _publish_indexed(
        self, event_id: str, image_id: str, image_url: str, taken_at: str | int, face_count: int
    ) -> None:
        await self._producer.send(
            cfg.topic_image_indexed,
            key=event_id.encode(),
            value=json.dumps(
                {
                    "event": "image_indexed",
                    "event_id": event_id,
                    "image_id": image_id,
                    "image_url": image_url,
                    "taken_at": taken_at,
                    "face_count": face_count,
                    "timestamp": int(time.time() * 1000),
                }
            ).encode(),
        )

    async def _publish_failed(self, event_id: str, image_id: str, error: str) -> None:
        await self._producer.send(
            cfg.topic_index_dlq,
            key=event_id.encode(),
            value=json.dumps(
                {
                    "event": "image_index_failed",
                    "event_id": event_id,
                    "image_id": image_id,
                    "error": error,
                    "timestamp": int(time.time() * 1000),
                }
            ).encode(),
        )


async def main() -> None:
    redis_client = aioredis.from_url(cfg.redis_url, decode_responses=False)
    faiss_registry = FaissIndexRegistry(
        redis_client=redis_client,
        dim=cfg.embedding_dim,
    )
    status_store = IndexStatusStore(redis_client)
    image_meta_store = ImageMetaStore(redis_client)

    consumer = AIOKafkaConsumer(
        cfg.topic_image_index,
        bootstrap_servers=cfg.kafka_brokers,
        group_id=cfg.kafka_group_id,
        auto_offset_reset="earliest",
        enable_auto_commit=False,  # manual commit after processing
        max_poll_records=cfg.batch_size * 2,
        fetch_max_bytes=52_428_800,  # 50MB per fetch
        session_timeout_ms=30_000,
        heartbeat_interval_ms=10_000,
    )

    producer = AIOKafkaProducer(
        bootstrap_servers=cfg.kafka_brokers,
        compression_type="lz4",
        acks="all",
        enable_idempotence=True,
        max_request_size=10_485_760,
    )

    fetcher = ImageFetcher(concurrency=32, timeout=30)
    worker_count = cfg.worker_processes or os.cpu_count()
    executor = ProcessPoolExecutor(max_workers=worker_count)

    await asyncio.gather(consumer.start(), producer.start(), fetcher.start())

    logger.info(
        "Indexer online — workers=%d batch_size=%d",
        worker_count,
        cfg.batch_size,
    )

    indexer = ImageIndexer(
        consumer=consumer,
        producer=producer,
        faiss_registry=faiss_registry,
        status_store=status_store,
        image_meta_store=image_meta_store,
        fetcher=fetcher,
        executor=executor,
    )

    try:
        await indexer.run()
    finally:
        await asyncio.gather(
            consumer.stop(), producer.stop(), fetcher.stop(), redis_client.aclose()
        )
        executor.shutdown(wait=False)


def _chunk(
    lst: list[tuple[bytes, str, str]],
    n: int,
) -> Generator[list[tuple[bytes, str, str]], None, None]:
    for i in range(0, len(lst), n):
        yield lst[i : i + n]


if __name__ == "__main__":
    asyncio.run(main())
