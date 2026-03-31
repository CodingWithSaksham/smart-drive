"""
tests/test_store.py

Full coverage for shared/store.py:
  - EmbeddingStore:    save_embedding, get_embedding, delete_embedding, embedding_exists
  - IndexStatusStore:  init_event, increment_indexed, increment_failed, get_status
  - ImageMetaStore:    save, get

All Redis I/O is mocked via AsyncMock — no real Redis needed.
"""

from __future__ import annotations

import json
import os
import sys
import time
from unittest.mock import AsyncMock

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from shared.store import (
    EMBEDDING_KEY,
    IMG_META_KEY,
    STATUS_KEY,
    EmbeddingStore,
    ImageMetaStore,
    IndexStatusStore,
)

# ── Redis mock factory ────────────────────────────────────────────────────────


def _make_redis(initial: dict | None = None):
    """
    Returns (mock, store_dict).
    mock.get(key) → store_dict[key] or None
    mock.set(key, value, **kw) → store_dict[key] = value
    mock.delete(key) → pops from store_dict, returns 1 or 0
    mock.exists(key) → 1 if key in store_dict else 0
    """
    store: dict = dict(initial or {})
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

    mock.get = AsyncMock(side_effect=_get)
    mock.set = AsyncMock(side_effect=_set)
    mock.delete = AsyncMock(side_effect=_delete)
    mock.exists = AsyncMock(side_effect=_exists)
    return mock, store


def _norm_vec(dim: int = 128, seed: int = 0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


# ─────────────────────────────────────────────────────────────────────────────
#  EmbeddingStore
# ─────────────────────────────────────────────────────────────────────────────


class TestEmbeddingStore:
    # ── save_embedding ────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_save_writes_to_correct_key(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        assert EMBEDDING_KEY.format(user_id="user_1") in store

    @pytest.mark.asyncio
    async def test_save_stores_valid_json(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec(128))
        raw = store[EMBEDDING_KEY.format(user_id="user_1")]
        payload = json.loads(raw)
        assert "embedding" in payload
        assert "user_id" in payload

    @pytest.mark.asyncio
    async def test_save_stores_user_id_in_payload(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_abc", _norm_vec())
        raw = store[EMBEDDING_KEY.format(user_id="user_abc")]
        payload = json.loads(raw)
        assert payload["user_id"] == "user_abc"

    @pytest.mark.asyncio
    async def test_save_stores_correct_embedding_values(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        emb = _norm_vec(128, seed=42)
        await es.save_embedding("user_1", emb)
        raw = store[EMBEDDING_KEY.format(user_id="user_1")]
        payload = json.loads(raw)
        restored = np.array(payload["embedding"], dtype=np.float32)
        assert np.allclose(emb, restored, atol=1e-6)

    @pytest.mark.asyncio
    async def test_save_stores_model_version(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec(), model_version="insightface")
        raw = store[EMBEDDING_KEY.format(user_id="user_1")]
        payload = json.loads(raw)
        assert payload["model_version"] == "insightface"

    @pytest.mark.asyncio
    async def test_save_default_model_version_is_v1(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        raw = store[EMBEDDING_KEY.format(user_id="user_1")]
        payload = json.loads(raw)
        assert payload["model_version"] == "v1"

    @pytest.mark.asyncio
    async def test_save_stores_created_at_timestamp(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        before = int(time.time() * 1000)
        await es.save_embedding("user_1", _norm_vec())
        after = int(time.time() * 1000)
        raw = store[EMBEDDING_KEY.format(user_id="user_1")]
        payload = json.loads(raw)
        assert before <= payload["created_at"] <= after

    @pytest.mark.asyncio
    async def test_save_overwrite_replaces_old_embedding(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        emb1 = _norm_vec(128, seed=1)
        emb2 = _norm_vec(128, seed=2)
        await es.save_embedding("user_1", emb1)
        await es.save_embedding("user_1", emb2)
        raw = store[EMBEDDING_KEY.format(user_id="user_1")]
        payload = json.loads(raw)
        restored = np.array(payload["embedding"], dtype=np.float32)
        assert np.allclose(emb2, restored, atol=1e-6)

    # get_embedding

    @pytest.mark.asyncio
    async def test_get_returns_none_for_unknown_user(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        result = await es.get_embedding("nonexistent_user")
        assert result is None

    @pytest.mark.asyncio
    async def test_get_returns_numpy_array(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        emb = _norm_vec(128)
        await es.save_embedding("user_1", emb)
        result = await es.get_embedding("user_1")
        assert isinstance(result, np.ndarray)

    @pytest.mark.asyncio
    async def test_get_returns_float32(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec(128))
        result = await es.get_embedding("user_1")

        assert result is not None
        assert result.dtype == np.float32

    @pytest.mark.asyncio
    async def test_get_correct_values_roundtrip(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        emb = _norm_vec(128, seed=99)
        await es.save_embedding("user_1", emb)
        result = await es.get_embedding("user_1")

        assert result is not None
        assert np.allclose(emb, result, atol=1e-6)

    @pytest.mark.asyncio
    async def test_get_correct_dim(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec(128))
        result = await es.get_embedding("user_1")

        assert result is not None
        assert result.shape == (128,)

    # ── delete_embedding ──────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_delete_returns_true_when_exists(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        result = await es.delete_embedding("user_1")
        assert result is True

    @pytest.mark.asyncio
    async def test_delete_returns_false_when_not_exists(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        result = await es.delete_embedding("ghost_user")
        assert result is False

    @pytest.mark.asyncio
    async def test_delete_removes_from_store(self):
        mock, store = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        await es.delete_embedding("user_1")
        assert EMBEDDING_KEY.format(user_id="user_1") not in store

    @pytest.mark.asyncio
    async def test_delete_then_get_returns_none(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        await es.delete_embedding("user_1")
        result = await es.get_embedding("user_1")
        assert result is None

    # ── embedding_exists ──────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_exists_returns_true_when_saved(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        assert await es.embedding_exists("user_1") is True

    @pytest.mark.asyncio
    async def test_exists_returns_false_when_not_saved(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        assert await es.embedding_exists("nobody") is False

    @pytest.mark.asyncio
    async def test_exists_false_after_delete(self):
        mock, _ = _make_redis()
        es = EmbeddingStore(mock)
        await es.save_embedding("user_1", _norm_vec())
        await es.delete_embedding("user_1")
        assert await es.embedding_exists("user_1") is False


# ─────────────────────────────────────────────────────────────────────────────
#  IndexStatusStore
# ─────────────────────────────────────────────────────────────────────────────


class TestIndexStatusStore:
    # ── init_event ────────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_init_writes_to_correct_key(self):
        mock, store = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", total_images=10)
        assert STATUS_KEY.format(event_id="evt_1") in store

    @pytest.mark.asyncio
    async def test_init_sets_status_to_indexing(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 5)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["status"] == "indexing"

    @pytest.mark.asyncio
    async def test_init_sets_total_images(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 42)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["total_images"] == 42

    @pytest.mark.asyncio
    async def test_init_zeros_indexed_and_failed(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["indexed_images"] == 0
        assert status["failed_images"] == 0

    @pytest.mark.asyncio
    async def test_init_stores_event_id(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_xyz", 1)
        status = await iss.get_status("evt_xyz")
        assert status is not None
        assert status["event_id"] == "evt_xyz"

    @pytest.mark.asyncio
    async def test_init_sets_started_at(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        before = int(time.time() * 1000)
        await iss.init_event("evt_1", 1)
        after = int(time.time() * 1000)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert before <= status["started_at"] <= after

    @pytest.mark.asyncio
    async def test_init_completed_at_is_zero(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 1)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["completed_at"] == 0

    # ── increment_indexed ─────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_increment_indexed_updates_count(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_indexed("evt_1", 3)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["indexed_images"] == 3

    @pytest.mark.asyncio
    async def test_increment_indexed_cumulative(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_indexed("evt_1", 3)
        await iss.increment_indexed("evt_1", 4)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["indexed_images"] == 7

    @pytest.mark.asyncio
    async def test_increment_indexed_marks_complete_at_total(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 5)
        await iss.increment_indexed("evt_1", 5)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["status"] == "complete"

    @pytest.mark.asyncio
    async def test_increment_indexed_sets_completed_at_when_done(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 3)
        before = int(time.time() * 1000)
        await iss.increment_indexed("evt_1", 3)
        after = int(time.time() * 1000)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert before <= status["completed_at"] <= after

    @pytest.mark.asyncio
    async def test_increment_indexed_default_count_is_1(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_indexed("evt_1")
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["indexed_images"] == 1

    @pytest.mark.asyncio
    async def test_increment_indexed_noop_for_unknown_event(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        # Should not raise
        await iss.increment_indexed("nonexistent_event", 1)

    @pytest.mark.asyncio
    async def test_increment_indexed_status_stays_indexing_below_total(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_indexed("evt_1", 9)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["status"] == "indexing"

    # ── increment_failed ──────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_increment_failed_updates_count(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_failed("evt_1", 2)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["failed_images"] == 2

    @pytest.mark.asyncio
    async def test_increment_failed_cumulative(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_failed("evt_1", 1)
        await iss.increment_failed("evt_1", 2)
        status = await iss.get_status("evt_1")
        assert status is not None
        assert status["failed_images"] == 3

    @pytest.mark.asyncio
    async def test_increment_failed_default_count_is_1(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_failed("evt_1")
        status = await iss.get_status("evt_1")

        assert status is not None
        assert status["failed_images"] == 1

    @pytest.mark.asyncio
    async def test_increment_failed_noop_for_unknown_event(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.increment_failed("ghost", 1)  # should not raise

    @pytest.mark.asyncio
    async def test_increment_failed_does_not_change_status(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 10)
        await iss.increment_failed("evt_1", 5)
        status = await iss.get_status("evt_1")

        assert status is not None
        assert status["status"] == "indexing"  # failures alone don't complete

    # ── get_status ────────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_get_status_returns_none_for_unknown(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        result = await iss.get_status("no_such_event")
        assert result is None

    @pytest.mark.asyncio
    async def test_get_status_returns_dict(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 1)
        result = await iss.get_status("evt_1")
        assert isinstance(result, dict)

    @pytest.mark.asyncio
    async def test_get_status_has_all_required_fields(self):
        mock, _ = _make_redis()
        iss = IndexStatusStore(mock)
        await iss.init_event("evt_1", 5)
        status = await iss.get_status("evt_1")
        for field in (
            "event_id",
            "total_images",
            "indexed_images",
            "failed_images",
            "status",
            "started_at",
            "completed_at",
        ):
            assert field in status, f"Missing field: {field}"


# ─────────────────────────────────────────────────────────────────────────────
#  ImageMetaStore
# ─────────────────────────────────────────────────────────────────────────────


class TestImageMetaStore:
    @pytest.mark.asyncio
    async def test_save_writes_to_correct_key(self):
        mock, store = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "https://example.com/img.jpg")
        key = IMG_META_KEY.format(event_id="evt_1", image_id="img_1")

        assert key in store

    @pytest.mark.asyncio
    async def test_save_stores_correct_image_id(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_abc", "https://example.com/img.jpg")
        meta = await ims.get("evt_1", "img_abc")

        assert meta is not None
        assert meta["image_id"] == "img_abc"

    @pytest.mark.asyncio
    async def test_save_stores_correct_image_url(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        url = "https://cdn.smartdrive.app/events/img.jpg"
        await ims.save("evt_1", "img_1", url)
        meta = await ims.get("evt_1", "img_1")

        assert meta is not None
        assert meta["image_url"] == url

    @pytest.mark.asyncio
    async def test_save_stores_correct_event_id(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_42", "img_1", "url")
        meta = await ims.get("evt_42", "img_1")

        assert meta is not None
        assert meta["event_id"] == "evt_42"

    @pytest.mark.asyncio
    async def test_save_stores_taken_at(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url", taken_at=999_000)
        meta = await ims.get("evt_1", "img_1")

        assert meta is not None
        assert meta["taken_at"] == 999_000

    @pytest.mark.asyncio
    async def test_save_default_taken_at_is_zero(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url")
        meta = await ims.get("evt_1", "img_1")

        assert meta is not None
        assert meta["taken_at"] == 0

    @pytest.mark.asyncio
    async def test_save_stores_face_count(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url", face_count=3)
        meta = await ims.get("evt_1", "img_1")

        assert meta is not None
        assert meta["face_count"] == 3

    @pytest.mark.asyncio
    async def test_save_default_face_count_is_zero(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url")
        meta = await ims.get("evt_1", "img_1")

        assert meta is not None
        assert meta["face_count"] == 0

    @pytest.mark.asyncio
    async def test_save_with_ttl_passes_ex_to_redis(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock, ttl=3600)
        await ims.save("evt_1", "img_1", "url")
        _, kwargs = mock.set.call_args
        assert kwargs.get("ex") == 3600

    @pytest.mark.asyncio
    async def test_save_without_ttl_no_ex_argument(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock, ttl=0)
        await ims.save("evt_1", "img_1", "url")
        _, kwargs = mock.set.call_args
        assert "ex" not in kwargs

    @pytest.mark.asyncio
    async def test_save_different_events_same_image_id_stored_separately(self):
        mock, store = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url_a")
        await ims.save("evt_2", "img_1", "url_b")
        key1 = IMG_META_KEY.format(event_id="evt_1", image_id="img_1")
        key2 = IMG_META_KEY.format(event_id="evt_2", image_id="img_1")
        assert key1 in store
        assert key2 in store
        assert store[key1] != store[key2]

    # ── get ───────────────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_get_returns_none_for_unknown(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        result = await ims.get("evt_1", "ghost_img")
        assert result is None

    @pytest.mark.asyncio
    async def test_get_returns_dict(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url")
        result = await ims.get("evt_1", "img_1")
        assert isinstance(result, dict)

    @pytest.mark.asyncio
    async def test_get_returns_all_fields(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url", taken_at=1234, face_count=2)
        result = await ims.get("evt_1", "img_1")

        assert result is not None
        for field in ("image_id", "image_url", "event_id", "taken_at", "face_count"):
            assert field in result

    @pytest.mark.asyncio
    async def test_get_wrong_event_returns_none(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url")
        result = await ims.get("evt_WRONG", "img_1")
        assert result is None

    @pytest.mark.asyncio
    async def test_get_wrong_image_id_returns_none(self):
        mock, _ = _make_redis()
        ims = ImageMetaStore(mock)
        await ims.save("evt_1", "img_1", "url")
        result = await ims.get("evt_1", "img_WRONG")
        assert result is None
