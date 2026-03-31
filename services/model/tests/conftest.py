import os
import sys

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))


# Common numpy fixtures


@pytest.fixture
def norm_vec_128():
    """A normalized 128-d float32 embedding vector."""
    rng = np.random.RandomState(42)
    v = rng.randn(128).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


@pytest.fixture
def tiny_jpeg_bytes():
    """Valid 8 x 8 JPEG bytes — smallest possible image for testing."""
    import cv2

    img = np.zeros((8, 8, 3), dtype=np.uint8)
    _, buf = cv2.imencode(".jpg", img)
    return buf.tobytes()


@pytest.fixture
def tiny_png_bytes():
    """Valid 8x8 PNG bytes."""
    import cv2

    img = np.random.randint(0, 256, (8, 8, 3), dtype=np.uint8)
    _, buf = cv2.imencode(".png", img)
    return buf.tobytes()


@pytest.fixture
def random_bgr_image():
    """Random 64x64 BGR uint8 numpy image (as OpenCV returns)."""
    rng = np.random.RandomState(0)
    return rng.randint(0, 256, (64, 64, 3), dtype=np.uint8)


# Event FAISS index fixture


@pytest.fixture
def empty_faiss_index():
    from shared.faiss_index import EventFaissIndex

    return EventFaissIndex("test_event", dim=128)


@pytest.fixture
async def populated_faiss_index():
    from shared.faiss_index import EventFaissIndex

    idx = EventFaissIndex("populated_event", dim=128)
    rng = np.random.RandomState(0)
    embs = []
    for _ in range(20):
        v = rng.randn(128).astype(np.float32)
        embs.append(v / (np.linalg.norm(v) + 1e-9))
    base_ts = 1_700_000_000_000
    await idx.add_batch(
        embs,
        [f"img_{i}" for i in range(20)],
        [base_ts + i * 3_600_000 for i in range(20)],
    )
    return idx


# Redis mock fixture


@pytest.fixture
def redis_mock():
    """Async Redis mock backed by a real dict."""
    from unittest.mock import AsyncMock

    store = {}
    mock = AsyncMock()

    async def _get(key):
        return store.get(key)

    async def _set(key, value, **kwargs):
        store[key] = value

    async def _delete(key):
        if key in store:
            del store[key]
            return 1
        return 0

    async def _exists(key):
        return 1 if key in store else 0

    async def _ping():
        return True

    mock.get = AsyncMock(side_effect=_get)
    mock.set = AsyncMock(side_effect=_set)
    mock.delete = AsyncMock(side_effect=_delete)
    mock.exists = AsyncMock(side_effect=_exists)
    mock.ping = AsyncMock(side_effect=_ping)
    mock._store = store  # expose for assertions
    return mock


# Store fixtures


@pytest.fixture
def embedding_store(redis_mock):
    from shared.store import EmbeddingStore

    return EmbeddingStore(redis_mock)


@pytest.fixture
def status_store(redis_mock):
    from shared.store import IndexStatusStore

    return IndexStatusStore(redis_mock, ttl=300)


@pytest.fixture
def image_meta_store(redis_mock):
    from shared.store import ImageMetaStore

    return ImageMetaStore(redis_mock)
