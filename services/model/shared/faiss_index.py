import asyncio
from dataclasses import dataclass
import io
import logging
import pickle
from types import ModuleType

import numpy as np
from redis.asyncio import Redis

logger = logging.getLogger(__name__)

# Lazily imported so the service can start even without faiss installed yet
_faiss: ModuleType | None = None


def _get_faiss() -> ModuleType:
    global _faiss
    if _faiss is None:
        import faiss

        _faiss = faiss
    return _faiss


# ──────────────────────────────────────────────────────────────────────────────


@dataclass
class IndexEntry:
    image_id: str
    taken_at: int  # unix ms, 0 if unknown


class EventFaissIndex:
    """
    FAISS index for one event.
    Stores face embeddings + maps internal FAISS ids → image metadata.
    """

    IVF_THRESHOLD = 5_000  # promote to IVF above this many vectors
    IVF_NLIST = 100

    def __init__(self, event_id: str, dim: int = 128) -> None:
        self.event_id = event_id
        self.dim = dim
        self._lock = asyncio.Lock()

        faiss = _get_faiss()
        self._index = faiss.IndexFlatIP(dim)  # Inner product on normalized = cosine
        self._id_map: dict[int, IndexEntry] = {}  # faiss internal id → metadata
        self._next_id: int = 0
        self._is_ivf = False

    # ── Public async API ──────────────────────────────────────────────────────

    async def add(self, embedding: np.ndarray, image_id: str, taken_at: int = 0) -> None:
        """Add a single face embedding to the index."""
        vec = _ensure_float32_2d(embedding)
        async with self._lock:
            await asyncio.get_event_loop().run_in_executor(
                None, self._add_sync, vec, image_id, taken_at
            )
            await self._maybe_promote()

    async def add_batch(
        self,
        embeddings: list[np.ndarray],
        image_ids: list[str],
        taken_ats: list[int] | None = None,
    ) -> None:
        """Add a batch of embeddings atomically."""
        if not embeddings:
            return
        taken_ats = taken_ats or [0] * len(embeddings)
        mat = np.vstack([_ensure_float32_2d(e) for e in embeddings])
        async with self._lock:
            await asyncio.get_event_loop().run_in_executor(
                None, self._add_batch_sync, mat, image_ids, taken_ats
            )
            await self._maybe_promote()

    async def search(
        self,
        query: np.ndarray,
        k: int = 50,
        min_score: float = 0.45,
    ) -> list[tuple[str, float]]:
        """
        Nearest-neighbor search.
        Returns list of (image_id, score) sorted by score desc.
        """
        vec = _ensure_float32_2d(query)
        loop = asyncio.get_event_loop()
        async with self._lock:
            scores, ids = await loop.run_in_executor(None, self._search_sync, vec, k)

        results: list[tuple[str, float]] = []
        for score, idx in zip(scores[0], ids[0]):
            if idx == -1 or score < min_score:
                continue
            entry = self._id_map.get(int(idx))
            if entry:
                results.append((entry.image_id, float(score)))
        return results

    async def search_with_timestamp(
        self,
        query: np.ndarray,
        k: int = 50,
        min_score: float = 0.45,
        start_ts: int = 0,
        end_ts: int = 0,
    ) -> list[tuple[str, float, int]]:
        """Search and filter by timestamp. Returns (image_id, score, taken_at)."""
        vec = _ensure_float32_2d(query)
        loop = asyncio.get_event_loop()
        async with self._lock:
            scores, ids = await loop.run_in_executor(None, self._search_sync, vec, k)

        results: list[tuple[str, float, int]] = []
        for score, idx in zip(scores[0], ids[0]):
            if idx == -1 or score < min_score:
                continue
            entry = self._id_map.get(int(idx))
            if not entry:
                continue
            if start_ts and entry.taken_at and entry.taken_at < start_ts:
                continue
            if end_ts and entry.taken_at and entry.taken_at > end_ts:
                continue
            results.append((entry.image_id, float(score), entry.taken_at))
        return results

    async def filter_by_timestamp(
        self, start_ts: int = 0, end_ts: int = 0
    ) -> list[tuple[str, int]]:
        """Pure timestamp filter (no face matching). Returns (image_id, taken_at)."""
        results = []
        async with self._lock:
            for entry in self._id_map.values():
                ts = entry.taken_at
                if start_ts and ts and ts < start_ts:
                    continue
                if end_ts and ts and ts > end_ts:
                    continue
                results.append((entry.image_id, ts))
        return results

    def serialize(self) -> bytes:
        """Serialize index to bytes for Redis storage."""
        faiss = _get_faiss()
        buf = io.BytesIO()
        faiss.write_index(self._index, faiss.PyCallbackIOWriter(buf.write))
        return pickle.dumps(
            {
                "index_bytes": buf.getvalue(),
                "id_map": self._id_map,
                "next_id": self._next_id,
                "dim": self.dim,
                "is_ivf": self._is_ivf,
            }
        )

    @classmethod
    def deserialize(cls, event_id: str, data: bytes) -> "EventFaissIndex":
        faiss = _get_faiss()
        payload = pickle.loads(data)
        obj = cls.__new__(cls)
        obj.event_id = event_id
        obj.dim = payload["dim"]
        obj._lock = asyncio.Lock()
        obj._id_map = payload["id_map"]
        obj._next_id = payload["next_id"]
        obj._is_ivf = payload["is_ivf"]
        buf = io.BytesIO(payload["index_bytes"])
        obj._index = faiss.read_index(faiss.PyCallbackIOReader(buf.read))
        return obj

    @property
    def size(self) -> int:
        return self._index.ntotal

    # ── Internal sync helpers (run in executor) ───────────────────────────────

    def _add_sync(self, vec: np.ndarray, image_id: str, taken_at: int) -> None:
        fid = self._next_id
        self._index.add(vec)
        self._id_map[fid] = IndexEntry(image_id=image_id, taken_at=taken_at)
        self._next_id += 1

    def _add_batch_sync(
        self,
        mat: np.ndarray,
        image_ids: list[str],
        taken_ats: list[int],
    ) -> None:
        start_id = self._next_id
        self._index.add(mat)
        for i, (img_id, ts) in enumerate(zip(image_ids, taken_ats)):
            self._id_map[start_id + i] = IndexEntry(image_id=img_id, taken_at=ts)
        self._next_id += len(image_ids)

    def _search_sync(self, vec: np.ndarray, k: int) -> tuple[np.ndarray, np.ndarray]:
        k = min(k, self._index.ntotal or 1)
        return self._index.search(vec, k)

    async def _maybe_promote(self) -> None:
        """Auto-promote flat index to IVF when it grows large."""
        if self._is_ivf or self._index.ntotal < self.IVF_THRESHOLD:
            return
        faiss = _get_faiss()
        logger.info(
            "Event %s: promoting FAISS index to IVF (size=%d)",
            self.event_id,
            self._index.ntotal,
        )
        quantizer = faiss.IndexFlatIP(self.dim)
        ivf = faiss.IndexIVFFlat(quantizer, self.dim, self.IVF_NLIST, faiss.METRIC_INNER_PRODUCT)

        # Collect all existing vectors
        all_vecs = self._index.reconstruct_n(0, self._index.ntotal)
        ivf.train(all_vecs)
        ivf.add(all_vecs)
        ivf.nprobe = 10  # search 10 clusters per query (balance speed/recall)
        self._index = ivf
        self._is_ivf = True


# ──────────────────────────────────────────────────────────────────────────────
#  Index Registry (in-memory, per query-service instance)
# ──────────────────────────────────────────────────────────────────────────────


class FaissIndexRegistry:
    """
    Manages in-memory FAISS indices per event.
    Indices are loaded from Redis on first access and cached locally.
    LRU eviction keeps memory bounded.
    """

    def __init__(self, redis_client: Redis, max_cached: int = 32, dim: int = 128) -> None:
        self._redis = redis_client
        self._cache: dict[str, EventFaissIndex] = {}
        self._access_order: list[str] = []
        self._max_cached = max_cached
        self._dim = dim
        self._lock = asyncio.Lock()

    async def get(self, event_id: str) -> EventFaissIndex:
        async with self._lock:
            if event_id in self._cache:
                self._touch(event_id)
                return self._cache[event_id]

            # Load from Redis
            data = await self._redis.get(f"faiss:{event_id}")
            if data:
                idx = EventFaissIndex.deserialize(event_id, data)
                logger.info("Loaded FAISS index for event %s (size=%d)", event_id, idx.size)
            else:
                idx = EventFaissIndex(event_id, dim=self._dim)
                logger.info("Created new FAISS index for event %s", event_id)

            self._cache[event_id] = idx
            self._touch(event_id)
            self._evict_if_needed()
            return idx

    async def persist(self, event_id: str) -> None:
        """Serialize and save index to Redis."""
        async with self._lock:
            idx = self._cache.get(event_id)
            if not idx:
                return
            data = await asyncio.get_event_loop().run_in_executor(None, idx.serialize)
            await self._redis.set(f"faiss:{event_id}", data)
            logger.debug("Persisted FAISS index for event %s (size=%d)", event_id, idx.size)

    def _touch(self, event_id: str) -> None:
        if event_id in self._access_order:
            self._access_order.remove(event_id)
        self._access_order.append(event_id)

    def _evict_if_needed(self) -> None:
        while len(self._cache) > self._max_cached:
            oldest = self._access_order.pop(0)
            del self._cache[oldest]
            logger.info("Evicted FAISS index for event %s from cache", oldest)


def _ensure_float32_2d(arr: np.ndarray) -> np.ndarray:
    arr = np.asarray(arr, dtype=np.float32)
    if arr.ndim == 1:
        arr = arr.reshape(1, -1)
    return arr
