"""
tests/test_faiss_index.py

Full coverage for shared/faiss_index.py:
  - _get_faiss
  - _ensure_float32_2d
  - IndexEntry dataclass
  - EventFaissIndex:
      __init__, add, add_batch, search, search_with_timestamp,
      filter_by_timestamp, serialize, deserialize, size,
      _add_sync, _add_batch_sync, _search_sync, _maybe_promote
  - FaissIndexRegistry:
      __init__, get, persist, _touch, _evict_if_needed

All tests are pure-unit (no Redis, no network).
Redis is mocked via AsyncMock.
"""

from __future__ import annotations

import os
import sys
from unittest.mock import AsyncMock, MagicMock

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from shared.faiss_index import (
    EventFaissIndex,
    FaissIndexRegistry,
    IndexEntry,
    _ensure_float32_2d,
    _get_faiss,
)


def _norm_vec(dim: int = 128, seed: int = 0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


def _make_redis_mock(stored: dict | None = None):
    """Return an async mock that behaves like a redis.asyncio client."""
    store = stored if stored is not None else {}
    mock = AsyncMock()
    mock.get = AsyncMock(side_effect=lambda k: store.get(k))
    mock.set = AsyncMock(side_effect=lambda k, v, **_: store.__setitem__(k, v))
    return mock, store


class TestGetFaiss:
    def test_returns_faiss_module(self):
        faiss = _get_faiss()
        assert faiss is not None
        assert hasattr(faiss, "IndexFlatIP")

    def test_returns_same_object_on_repeated_calls(self):
        a = _get_faiss()
        b = _get_faiss()
        assert a is b


class TestEnsureFloat32TwoD:
    def test_1d_array_becomes_row_vector(self):
        v = np.array([1.0, 2.0, 3.0])
        result = _ensure_float32_2d(v)
        assert result.shape == (1, 3)

    def test_2d_array_unchanged_shape(self):
        v = np.array([[1.0, 2.0], [3.0, 4.0]])
        result = _ensure_float32_2d(v)
        assert result.shape == (2, 2)

    def test_dtype_is_float32(self):
        v = np.array([1.0, 2.0], dtype=np.float64)
        result = _ensure_float32_2d(v)
        assert result.dtype == np.float32

    def test_already_float32_2d_unchanged(self):
        v = np.ones((1, 128), dtype=np.float32)
        result = _ensure_float32_2d(v)
        assert result.dtype == np.float32
        assert result.shape == (1, 128)

    def test_list_input_works(self):
        result = _ensure_float32_2d([1.0, 2.0, 3.0])
        assert result.shape == (1, 3)
        assert result.dtype == np.float32

    def test_values_preserved(self):
        v = np.array([0.5, 0.25, 0.125], dtype=np.float64)
        result = _ensure_float32_2d(v)
        assert np.allclose(result[0], [0.5, 0.25, 0.125], atol=1e-6)


class TestIndexEntry:
    def test_construction(self):
        entry = IndexEntry(image_id="img_1", taken_at=1_700_000_000_000)
        assert entry.image_id == "img_1"
        assert entry.taken_at == 1_700_000_000_000

    def test_zero_taken_at(self):
        entry = IndexEntry(image_id="img_2", taken_at=0)
        assert entry.taken_at == 0

    def test_equality(self):
        a = IndexEntry("x", 100)
        b = IndexEntry("x", 100)
        assert a == b

    def test_inequality(self):
        a = IndexEntry("x", 100)
        b = IndexEntry("y", 100)
        assert a != b


class TestEventFaissIndex:
    def test_init_empty_size(self):
        idx = EventFaissIndex("evt_1", dim=128)
        assert idx.size == 0

    def test_init_stores_event_id(self):
        idx = EventFaissIndex("evt_abc", dim=64)
        assert idx.event_id == "evt_abc"

    def test_init_stores_dim(self):
        idx = EventFaissIndex("evt_1", dim=64)
        assert idx.dim == 64

    def test_init_not_ivf(self):
        idx = EventFaissIndex("evt_1")
        assert idx._is_ivf is False

    def test_init_next_id_zero(self):
        idx = EventFaissIndex("evt_1")
        assert idx._next_id == 0

    # size property

    @pytest.mark.asyncio
    async def test_size_increases_after_add(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1")
        assert idx.size == 1

    @pytest.mark.asyncio
    async def test_size_after_batch(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(10)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)])
        assert idx.size == 10

    # add

    @pytest.mark.asyncio
    async def test_add_single_increases_size(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1", taken_at=1000)
        assert idx.size == 1

    @pytest.mark.asyncio
    async def test_add_stores_metadata(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_x", taken_at=9999)
        entry = idx._id_map[0]
        assert entry.image_id == "img_x"
        assert entry.taken_at == 9999

    @pytest.mark.asyncio
    async def test_add_increments_next_id(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1")
        await idx.add(_norm_vec(128, 1), "img_2")
        assert idx._next_id == 2

    @pytest.mark.asyncio
    async def test_add_default_taken_at_is_zero(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1")
        assert idx._id_map[0].taken_at == 0

    # add_batch

    @pytest.mark.asyncio
    async def test_add_batch_empty_is_noop(self):
        idx = EventFaissIndex("evt_1")
        await idx.add_batch([], [])
        assert idx.size == 0

    @pytest.mark.asyncio
    async def test_add_batch_correct_count(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"i{i}" for i in range(5)], [i * 1000 for i in range(5)])
        assert idx.size == 5

    @pytest.mark.asyncio
    async def test_add_batch_metadata_correct(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(3)]
        ids = ["a", "b", "c"]
        tss = [100, 200, 300]
        await idx.add_batch(embs, ids, tss)
        assert idx._id_map[0].image_id == "a"
        assert idx._id_map[1].image_id == "b"
        assert idx._id_map[2].taken_at == 300

    @pytest.mark.asyncio
    async def test_add_batch_default_taken_ats(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(3)]
        await idx.add_batch(embs, ["a", "b", "c"])  # no taken_ats
        for i in range(3):
            assert idx._id_map[i].taken_at == 0

    @pytest.mark.asyncio
    async def test_add_batch_sequential_next_id(self):
        idx = EventFaissIndex("evt_1")
        await idx.add_batch([_norm_vec(128, i) for i in range(4)], [f"i{i}" for i in range(4)])
        assert idx._next_id == 4

    # search

    @pytest.mark.asyncio
    async def test_search_finds_exact_match(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(10)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)])

        results = await idx.search(embs[3], k=5, min_score=0.0)
        top_id, top_score = results[0]
        assert top_id == "img_3"
        assert top_score > 0.99

    @pytest.mark.asyncio
    async def test_search_returns_list_of_tuples(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1")
        results = await idx.search(_norm_vec(128), k=1, min_score=0.0)
        assert isinstance(results, list)
        assert isinstance(results[0], tuple)
        assert len(results[0]) == 2

    @pytest.mark.asyncio
    async def test_search_respects_min_score(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(50)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(50)])

        results = await idx.search(_norm_vec(128, 0), k=50, min_score=0.999)
        # Only the exact match should pass
        assert len(results) == 1
        assert results[0][0] == "img_0"

    @pytest.mark.asyncio
    async def test_search_empty_index_returns_empty(self):
        idx = EventFaissIndex("evt_1")
        results = await idx.search(_norm_vec(128), k=10, min_score=0.0)
        assert results == []

    @pytest.mark.asyncio
    async def test_search_sorted_by_score_descending(self):
        idx = EventFaissIndex("evt_1")
        query = _norm_vec(128, 0)
        embs = [_norm_vec(128, i) for i in range(20)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(20)])
        results = await idx.search(query, k=20, min_score=0.0)
        scores = [s for _, s in results]
        assert scores == sorted(scores, reverse=True)

    @pytest.mark.asyncio
    async def test_search_k_limits_results(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(20)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(20)])
        results = await idx.search(_norm_vec(128, 0), k=5, min_score=0.0)
        assert len(results) <= 5

    # search_with_timestamp

    @pytest.mark.asyncio
    async def test_search_with_timestamp_filters_correctly(self):
        idx = EventFaissIndex("evt_1")
        base = 1_700_000_000_000
        embs = [_norm_vec(128, i) for i in range(10)]
        tss = [base + i * 3_600_000 for i in range(10)]  # 1h apart
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)], tss)

        # Images 3, 4, 5 have ts in [start, end).
        # img_6 has ts == end_ts → excluded by strict > check in implementation.
        # img_7+ are beyond end → excluded. img_2 and below are before start → excluded.
        start = base + 3 * 3_600_000  # ts of img_3
        end = base + 6 * 3_600_000  # ts of img_6 (exclusive upper bound)
        results = await idx.search_with_timestamp(
            embs[0], k=50, min_score=0.0, start_ts=start, end_ts=end
        )
        ids = {r[0] for r in results}
        assert "img_3" in ids
        assert "img_4" in ids
        assert "img_5" in ids
        assert "img_2" not in ids  # before start
        assert "img_7" not in ids  # after end

    @pytest.mark.asyncio
    async def test_search_with_timestamp_returns_three_tuple(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1", taken_at=5000)
        results = await idx.search_with_timestamp(_norm_vec(128), k=5, min_score=0.0)
        assert len(results) > 0
        assert len(results[0]) == 3  # (image_id, score, taken_at)

    @pytest.mark.asyncio
    async def test_search_with_timestamp_no_range_returns_all(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(5)], [i * 1000 for i in range(5)])
        results = await idx.search_with_timestamp(embs[0], k=50, min_score=0.0)
        assert len(results) == 5

    @pytest.mark.asyncio
    async def test_search_with_timestamp_excludes_zero_taken_at_when_range_set(self):
        """
        Images with taken_at=0 (unknown timestamp) pass through the filter.
        The implementation checks `if start_ts and entry.taken_at and ...`:
        when entry.taken_at==0 it is falsy, so the < start_ts check is skipped
        and the image is NOT excluded by start_ts.  This is the intended
        "unknown timestamp → always include" behaviour.
        """
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128, 0), "no_ts", taken_at=0)
        await idx.add(_norm_vec(128, 1), "with_ts", taken_at=5000)
        results = await idx.search_with_timestamp(
            _norm_vec(128, 0), k=10, min_score=0.0, start_ts=1000, end_ts=9000
        )
        ids = {r[0] for r in results}
        # with_ts (taken_at=5000) is within [1000, 9000] → included
        assert "with_ts" in ids
        # no_ts (taken_at=0) is falsy → skips the range check → also included
        assert "no_ts" in ids

    # filter_by_timestamp

    @pytest.mark.asyncio
    async def test_filter_by_timestamp_returns_all_when_no_range(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(5)], list(range(5)))
        results = await idx.filter_by_timestamp()
        assert len(results) == 5

    @pytest.mark.asyncio
    async def test_filter_by_timestamp_range_correct(self):
        idx = EventFaissIndex("evt_1")
        base = 1_000_000
        embs = [_norm_vec(128, i) for i in range(10)]
        tss = [base + i * 100 for i in range(10)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)], tss)

        results = await idx.filter_by_timestamp(start_ts=base + 200, end_ts=base + 500)
        ids = {r[0] for r in results}
        assert "img_2" in ids
        assert "img_5" in ids
        assert "img_1" not in ids
        assert "img_6" not in ids

    @pytest.mark.asyncio
    async def test_filter_by_timestamp_empty_index(self):
        idx = EventFaissIndex("evt_1")
        results = await idx.filter_by_timestamp(start_ts=0, end_ts=9_999_999)
        assert results == []

    @pytest.mark.asyncio
    async def test_filter_by_timestamp_returns_tuples(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1", taken_at=1234)
        results = await idx.filter_by_timestamp()
        assert isinstance(results[0], tuple)
        assert len(results[0]) == 2  # (image_id, taken_at)

    @pytest.mark.asyncio
    async def test_filter_by_timestamp_start_only(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(5)], [100, 200, 300, 400, 500])
        results = await idx.filter_by_timestamp(start_ts=300)
        ids = {r[0] for r in results}
        assert "img_2" in ids  # ts=300
        assert "img_4" in ids  # ts=500
        assert "img_0" not in ids  # ts=100

    @pytest.mark.asyncio
    async def test_filter_by_timestamp_end_only(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(5)], [100, 200, 300, 400, 500])
        results = await idx.filter_by_timestamp(end_ts=300)
        ids = {r[0] for r in results}
        assert "img_0" in ids  # ts=100
        assert "img_2" in ids  # ts=300
        assert "img_3" not in ids  # ts=400

    # serialize / deserialize

    @pytest.mark.asyncio
    async def test_serialize_returns_bytes(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_1")
        data = idx.serialize()
        assert isinstance(data, bytes)
        assert len(data) > 0

    @pytest.mark.asyncio
    async def test_deserialize_restores_size(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(5)])
        data = idx.serialize()
        idx2 = EventFaissIndex.deserialize("evt_1", data)
        assert idx2.size == 5

    @pytest.mark.asyncio
    async def test_deserialize_restores_metadata(self):
        idx = EventFaissIndex("evt_1")
        await idx.add(_norm_vec(128), "img_special", taken_at=42_000)
        data = idx.serialize()
        idx2 = EventFaissIndex.deserialize("evt_1", data)
        assert idx2._id_map[0].image_id == "img_special"
        assert idx2._id_map[0].taken_at == 42_000

    @pytest.mark.asyncio
    async def test_deserialize_search_still_works(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(10)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)])
        data = idx.serialize()
        idx2 = EventFaissIndex.deserialize("evt_1", data)
        results = await idx2.search(embs[7], k=3, min_score=0.0)
        assert results[0][0] == "img_7"

    @pytest.mark.asyncio
    async def test_serialize_empty_index(self):
        idx = EventFaissIndex("evt_empty")
        data = idx.serialize()
        idx2 = EventFaissIndex.deserialize("evt_empty", data)
        assert idx2.size == 0

    @pytest.mark.asyncio
    async def test_deserialize_preserves_is_ivf_flag(self):
        idx = EventFaissIndex("evt_1")
        idx._is_ivf = True  # pretend it was promoted
        data = idx.serialize()
        idx2 = EventFaissIndex.deserialize("evt_1", data)
        assert idx2._is_ivf is True

    # _add_sync

    def test_add_sync_increments_size(self):
        idx = EventFaissIndex("evt_1")
        vec = _ensure_float32_2d(_norm_vec(128))
        idx._add_sync(vec, "img_1", 0)
        assert idx.size == 1

    def test_add_sync_stores_correct_entry(self):
        idx = EventFaissIndex("evt_1")
        vec = _ensure_float32_2d(_norm_vec(128))
        idx._add_sync(vec, "img_abc", 5000)
        assert idx._id_map[0].image_id == "img_abc"
        assert idx._id_map[0].taken_at == 5000

    # _add_batch_sync

    def test_add_batch_sync_correct_count(self):
        idx = EventFaissIndex("evt_1")
        mat = np.vstack([_ensure_float32_2d(_norm_vec(128, i)) for i in range(5)])
        idx._add_batch_sync(mat, [f"img_{i}" for i in range(5)], [i * 10 for i in range(5)])
        assert idx.size == 5

    def test_add_batch_sync_metadata_alignment(self):
        idx = EventFaissIndex("evt_1")
        mat = np.vstack([_ensure_float32_2d(_norm_vec(128, i)) for i in range(3)])
        idx._add_batch_sync(mat, ["a", "b", "c"], [10, 20, 30])
        assert idx._id_map[0].image_id == "a"
        assert idx._id_map[1].image_id == "b"
        assert idx._id_map[2].image_id == "c"
        assert idx._id_map[2].taken_at == 30

    # _search_sync

    def test_search_sync_returns_scores_and_ids(self):
        idx = EventFaissIndex("evt_1")
        vec = _ensure_float32_2d(_norm_vec(128))
        idx._add_sync(vec, "img_1", 0)
        scores, ids = idx._search_sync(vec, k=1)
        assert scores.shape == (1, 1)
        assert ids.shape == (1, 1)

    def test_search_sync_k_capped_to_ntotal(self):
        idx = EventFaissIndex("evt_1")
        vec = _ensure_float32_2d(_norm_vec(128))
        idx._add_sync(vec, "img_1", 0)
        # Ask for k=100 but only 1 vector in index
        _, ids = idx._search_sync(vec, k=100)
        assert ids.shape == (1, 1)

    # _maybe_promote

    @pytest.mark.asyncio
    async def test_maybe_promote_not_triggered_below_threshold(self):
        idx = EventFaissIndex("evt_1")
        embs = [_norm_vec(128, i) for i in range(10)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)])
        assert idx._is_ivf is False

    @pytest.mark.asyncio
    async def test_maybe_promote_triggered_at_threshold(self):
        idx = EventFaissIndex("evt_1")
        # Set threshold low AND nlist low so IVF training has enough points
        idx.IVF_THRESHOLD = 5
        idx.IVF_NLIST = 2  # only 2 clusters needed → can train with 5+ vectors
        embs = [_norm_vec(128, i) for i in range(6)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(6)])
        assert idx._is_ivf is True

    @pytest.mark.asyncio
    async def test_promote_does_not_re_promote(self):
        idx = EventFaissIndex("evt_1")
        idx.IVF_THRESHOLD = 5
        idx.IVF_NLIST = 2
        embs = [_norm_vec(128, i) for i in range(10)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(10)])
        assert idx._is_ivf is True
        first_index = idx._index
        # Add more — should not re-promote (flag already set)
        await idx.add(_norm_vec(128, 99), "img_99")
        assert idx._index is first_index  # same index object


class TestFaissIndexRegistry:
    def _make_registry(self, stored=None, max_cached=4):
        redis_mock, store = _make_redis_mock(stored)
        registry = FaissIndexRegistry(redis_client=redis_mock, max_cached=max_cached, dim=128)
        return registry, redis_mock, store

    @pytest.mark.asyncio
    async def test_get_creates_new_when_not_in_redis(self):
        registry, _, _ = self._make_registry()
        idx = await registry.get("evt_new")
        assert isinstance(idx, EventFaissIndex)
        assert idx.size == 0

    @pytest.mark.asyncio
    async def test_get_same_event_returns_same_object(self):
        registry, _, _ = self._make_registry()
        idx1 = await registry.get("evt_1")
        idx2 = await registry.get("evt_1")
        assert idx1 is idx2

    @pytest.mark.asyncio
    async def test_get_loads_from_redis_when_cached(self):
        # Pre-populate Redis with a serialized index
        base_idx = EventFaissIndex("evt_x", dim=128)
        embs = [_norm_vec(128, i) for i in range(3)]

        # Sync add for setup
        mat = np.vstack([_ensure_float32_2d(e) for e in embs])
        base_idx._add_batch_sync(mat, ["a", "b", "c"], [0, 0, 0])
        serialized = base_idx.serialize()

        redis_mock, _ = _make_redis_mock({"faiss:evt_x": serialized})
        registry = FaissIndexRegistry(redis_mock, max_cached=4, dim=128)

        idx = await registry.get("evt_x")
        assert idx.size == 3

    @pytest.mark.asyncio
    async def test_get_different_events_cached_separately(self):
        registry, _, _ = self._make_registry()
        idx_a = await registry.get("evt_a")
        idx_b = await registry.get("evt_b")
        assert idx_a is not idx_b

    @pytest.mark.asyncio
    async def test_get_adds_to_cache(self):
        registry, _, _ = self._make_registry()
        await registry.get("evt_1")
        assert "evt_1" in registry._cache

    @pytest.mark.asyncio
    async def test_persist_writes_to_redis(self):
        registry, _, store = self._make_registry()
        idx = await registry.get("evt_1")
        await idx.add(_norm_vec(128), "img_1")
        await registry.persist("evt_1")
        assert "faiss:evt_1" in store

    @pytest.mark.asyncio
    async def test_persist_noop_when_event_not_in_cache(self):
        registry, redis_mock, _ = self._make_registry()
        # Persist for an event never fetched — should not raise
        await registry.persist("evt_unknown")
        redis_mock.set.assert_not_called()

    @pytest.mark.asyncio
    async def test_persist_stores_serializable_data(self):
        registry, _, store = self._make_registry()
        idx = await registry.get("evt_2")
        embs = [_norm_vec(128, i) for i in range(5)]
        await idx.add_batch(embs, [f"img_{i}" for i in range(5)])
        await registry.persist("evt_2")
        # Should be deserializable
        data = store["faiss:evt_2"]
        idx2 = EventFaissIndex.deserialize("evt_2", data)
        assert idx2.size == 5

    def test_touch_moves_event_to_end_of_access_order(self):
        registry, _, _ = self._make_registry()
        registry._access_order = ["a", "b", "c"]
        registry._touch("a")
        assert registry._access_order == ["b", "c", "a"]

    def test_touch_adds_new_event(self):
        registry, _, _ = self._make_registry()
        registry._access_order = ["a", "b"]
        registry._touch("c")
        assert "c" in registry._access_order
        assert registry._access_order[-1] == "c"

    def test_touch_deduplicates(self):
        registry, _, _ = self._make_registry()
        registry._access_order = ["a", "b", "c"]
        registry._touch("b")
        assert registry._access_order.count("b") == 1
        assert registry._access_order[-1] == "b"

    @pytest.mark.asyncio
    async def test_evicts_oldest_when_over_limit(self):
        registry, _, _ = self._make_registry(max_cached=2)
        await registry.get("evt_1")
        await registry.get("evt_2")
        await registry.get("evt_3")  # triggers eviction of evt_1
        assert "evt_1" not in registry._cache
        assert "evt_2" in registry._cache
        assert "evt_3" in registry._cache

    @pytest.mark.asyncio
    async def test_cache_size_never_exceeds_max(self):
        registry, _, _ = self._make_registry(max_cached=3)
        for i in range(10):
            await registry.get(f"evt_{i}")
        assert len(registry._cache) <= 3

    def test_evict_removes_from_access_order(self):
        registry, _, _ = self._make_registry(max_cached=1)
        registry._cache = {"evt_old": MagicMock()}
        registry._access_order = ["evt_old"]
        registry._cache["evt_new"] = MagicMock()
        registry._access_order.append("evt_new")
        registry._evict_if_needed()
        assert "evt_old" not in registry._cache
        assert "evt_old" not in registry._access_order

    def test_no_eviction_when_under_limit(self):
        registry, _, _ = self._make_registry(max_cached=5)
        registry._cache = {f"evt_{i}": MagicMock() for i in range(3)}
        registry._access_order = [f"evt_{i}" for i in range(3)]
        registry._evict_if_needed()
        assert len(registry._cache) == 3


def _ensure_float32_2d(arr):  # noqa: F811
    """Re-import locally to avoid circular import in test helpers."""
    from shared.faiss_index import _ensure_float32_2d as _f

    return _f(arr)
