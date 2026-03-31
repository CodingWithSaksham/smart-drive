"""
tests/test_pipeline.py

Integration tests for the CV pipeline.
Runs against real Redis + Kafka (use docker-compose up first).
For unit tests, see test_face_model.py and test_faiss.py.
"""

from __future__ import annotations

import os
import time

import numpy as np
import pytest
import redis.asyncio as aioredis

REDIS_URL = os.getenv("REDIS_URL", "redis://localhost:6379/0")


def _fake_embedding(dim: int = 128, seed: int = 0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


@pytest.mark.asyncio
async def test_embedding_store_roundtrip():
    from shared.store import EmbeddingStore

    r = aioredis.from_url(REDIS_URL, decode_responses=False)
    store = EmbeddingStore(r)

    user_id = f"test_user_{int(time.time())}"
    emb = _fake_embedding(128, seed=42)

    await store.save_embedding(user_id, emb)
    fetched = await store.get_embedding(user_id)

    assert fetched is not None
    assert fetched.shape == (128,)
    assert np.allclose(emb, fetched, atol=1e-5)

    deleted = await store.delete_embedding(user_id)
    assert deleted is True

    assert await store.get_embedding(user_id) is None
    await r.aclose()


@pytest.mark.asyncio
async def test_faiss_add_and_search():
    from shared.faiss_index import EventFaissIndex

    idx = EventFaissIndex(event_id="test_event", dim=128)

    # Add 100 random embeddings
    n = 100
    embeddings = [_fake_embedding(128, seed=i) for i in range(n)]
    image_ids = [f"img_{i}" for i in range(n)]
    taken_ats = [int(time.time() * 1000) + i * 60_000 for i in range(n)]

    await idx.add_batch(embeddings, image_ids, taken_ats)
    assert idx.size == n

    # Query with the first embedding — should return img_0 as top hit
    results = await idx.search(embeddings[0], k=5, min_score=0.0)
    assert len(results) > 0
    top_id, top_score = results[0]
    assert top_id == "img_0"
    assert top_score > 0.99  # exact match


@pytest.mark.asyncio
async def test_faiss_timestamp_filter():
    from shared.faiss_index import EventFaissIndex

    idx = EventFaissIndex(event_id="test_ts", dim=128)
    base_ts = 1_700_000_000_000  # some fixed ms timestamp

    embs = [_fake_embedding(128, seed=i) for i in range(20)]
    ids = [f"img_{i}" for i in range(20)]
    tss = [base_ts + i * 3_600_000 for i in range(20)]  # 1 hour apart

    await idx.add_batch(embs, ids, tss)

    # Filter: images 5 - 10 (hours 5 to 10)
    start = base_ts + 5 * 3_600_000
    end = base_ts + 10 * 3_600_000
    results = await idx.filter_by_timestamp(start_ts=start, end_ts=end)

    result_ids = {r[0] for r in results}
    assert "img_5" in result_ids
    assert "img_10" in result_ids
    assert "img_4" not in result_ids
    assert "img_11" not in result_ids


@pytest.mark.asyncio
async def test_faiss_serialize_deserialize():
    from shared.faiss_index import EventFaissIndex

    idx = EventFaissIndex(event_id="ser_test", dim=128)
    embs = [_fake_embedding(128, seed=i) for i in range(10)]
    await idx.add_batch(embs, [f"img_{i}" for i in range(10)], [0] * 10)

    # Serialize → deserialize → search should still work
    data = idx.serialize()
    idx2 = EventFaissIndex.deserialize("ser_test", data)

    assert idx2.size == 10
    results = await idx2.search(embs[3], k=3, min_score=0.0)
    assert results[0][0] == "img_3"


def test_exif_no_crash_on_garbage():
    from shared.exif import extract_taken_at

    result = extract_taken_at(b"not an image")
    assert result == 0


def test_exif_no_crash_on_empty():
    from shared.exif import extract_taken_at

    result = extract_taken_at(b"")
    assert result == 0


def test_face_model_loads():
    """Verify face_recognition model loads without error."""
    try:
        from shared.face_model import load_model

        model = load_model("face_recognition")
        assert model.embedding_dim == 128
    except ImportError:
        pytest.skip("face_recognition not installed")


def test_decode_image_invalid():
    from shared.face_model import decode_image

    with pytest.raises(ValueError):
        decode_image(b"not_image_bytes")


@pytest.mark.asyncio
async def test_status_store_lifecycle():
    from shared.store import IndexStatusStore

    r = aioredis.from_url(REDIS_URL, decode_responses=False)
    store = IndexStatusStore(r, ttl=300)

    event_id = f"evt_{int(time.time())}"
    await store.init_event(event_id, total_images=10)

    status = await store.get_status(event_id)
    assert status is not None
    assert status["status"] == "indexing"
    assert status["total_images"] == 10
    assert status["indexed_images"] == 0

    await store.increment_indexed(event_id, 5)
    status = await store.get_status(event_id)

    assert status is not None
    assert status["indexed_images"] == 5
    assert status["status"] == "indexing"

    await store.increment_indexed(event_id, 5)
    status = await store.get_status(event_id)

    assert status is not None
    assert status["indexed_images"] == 10
    assert status["status"] == "complete"

    await r.aclose()
