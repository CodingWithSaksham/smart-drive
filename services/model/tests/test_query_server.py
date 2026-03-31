"""
tests/test_query_server.py

Full coverage for query/server.py:
  - _make_image_match / _make_status_response / _make_health_response
  - QueryServicer: filter_by_person, filter_by_timestamp, filter_combined,
                   event_index_status, health

All dependencies (FAISS, Redis, Kafka) are mocked via AsyncMock.
Streaming methods (async generators) are tested by collecting all yielded values.
"""

from __future__ import annotations

import os
import sys
from unittest.mock import AsyncMock, MagicMock

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from query.server import (
    QueryServicer,
    _make_health_response,
    _make_image_match,
    _make_status_response,
)

# ── Helpers ───────────────────────────────────────────────────────────────────


def _norm_vec(dim=128, seed=0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


def _make_faiss_index(size=10, search_results=None, ts_results=None, ts_search_results=None):
    idx = AsyncMock()
    idx.size = size
    idx.search = AsyncMock(return_value=search_results or [])
    idx.filter_by_timestamp = AsyncMock(return_value=ts_results or [])
    idx.search_with_timestamp = AsyncMock(return_value=ts_search_results or [])
    return idx


def _make_faiss_registry(index=None):
    reg = AsyncMock()
    reg.get = AsyncMock(return_value=index or _make_faiss_index())
    return reg


def _make_embedding_store(embedding=None):
    store = AsyncMock()
    store.get_embedding = AsyncMock(return_value=embedding)
    return store


def _make_meta_store(meta=None):
    store = AsyncMock()
    store.get = AsyncMock(return_value=meta or {"image_url": "http://url", "taken_at": 0})
    return store


def _make_status_store(status=None):
    store = AsyncMock()
    store.get_status = AsyncMock(return_value=status)
    return store


def _make_request(**kwargs):
    req = MagicMock()
    for k, v in kwargs.items():
        setattr(req, k, v)
    return req


def _make_context():
    ctx = AsyncMock()
    ctx.abort = AsyncMock()
    return ctx


def _make_servicer(faiss_idx=None, embedding=None, meta=None, status=None):
    idx = faiss_idx or _make_faiss_index()
    reg = _make_faiss_registry(idx)
    emb_store = _make_embedding_store(embedding)
    meta_store = _make_meta_store(meta)
    status_store = _make_status_store(status)
    servicer = QueryServicer(
        faiss_registry=reg,
        embedding_store=emb_store,
        image_meta_store=meta_store,
        status_store=status_store,
    )
    return servicer, idx


async def _collect_stream(async_gen):
    """Collect all values from an async generator (streaming gRPC response)."""
    results = []
    async for item in async_gen:
        results.append(item)
    return results


#  Response stub factories


class TestResponseFactories:
    def test_make_image_match_fields(self):
        m = _make_image_match(
            image_id="img_1",
            image_url="http://url",
            confidence=0.9,
            taken_at=5000,
            event_id="evt_1",
        )
        assert m.image_id == "img_1"
        assert m.image_url == "http://url"
        assert m.confidence == 0.9
        assert m.taken_at == 5000
        assert m.event_id == "evt_1"

    def test_make_status_response_fields(self):
        r = _make_status_response(
            event_id="e",
            total_images=10,
            indexed_images=5,
            failed_images=1,
            status="indexing",
            started_at=0,
            completed_at=0,
        )
        assert r.event_id == "e"
        assert r.total_images == 10

    def test_make_health_response(self):
        r = _make_health_response(healthy=True, version="1.0.0", message="ok")
        assert r.healthy is True
        assert r.version == "1.0.0"


#  QueryServicer.health


class TestHealth:
    @pytest.mark.asyncio
    async def test_health_returns_healthy_true(self):
        servicer, _ = _make_servicer()
        resp = await servicer.health(MagicMock(), _make_context())
        assert resp.healthy is True

    @pytest.mark.asyncio
    async def test_health_returns_version(self):
        servicer, _ = _make_servicer()
        resp = await servicer.health(MagicMock(), _make_context())
        assert resp.version == "1.0.0"

    @pytest.mark.asyncio
    async def test_health_message_ok(self):
        servicer, _ = _make_servicer()
        resp = await servicer.health(MagicMock(), _make_context())
        assert resp.message == "ok"


#  QueryServicer.event_index_status


class TestEventIndexStatus:
    @pytest.mark.asyncio
    async def test_returns_status_when_found(self):
        status = {
            "event_id": "evt_1",
            "total_images": 10,
            "indexed_images": 7,
            "failed_images": 0,
            "status": "indexing",
            "started_at": 0,
            "completed_at": 0,
        }
        servicer, _ = _make_servicer(status=status)
        req = _make_request(event_id="evt_1")
        resp = await servicer.event_index_status(req, _make_context())
        assert resp.event_id == "evt_1"
        assert resp.total_images == 10

    @pytest.mark.asyncio
    async def test_aborts_when_not_found(self):
        servicer, _ = _make_servicer(status=None)
        req = _make_request(event_id="missing_evt")
        ctx = _make_context()
        await servicer.event_index_status(req, ctx)
        ctx.abort.assert_called_once()

    @pytest.mark.asyncio
    async def test_calls_get_status_with_event_id(self):
        status = {
            "event_id": "evt_2",
            "total_images": 5,
            "indexed_images": 5,
            "failed_images": 0,
            "status": "complete",
            "started_at": 0,
            "completed_at": 1,
        }
        servicer, _ = _make_servicer(status=status)
        req = _make_request(event_id="evt_2")
        await servicer.event_index_status(req, _make_context())
        servicer._status.get_status.assert_called_once_with("evt_2")


#  QueryServicer.filter_by_person


class TestFilterByPerson:
    @pytest.mark.asyncio
    async def test_aborts_when_no_embedding(self):
        servicer, _ = _make_servicer(embedding=None)
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        ctx = _make_context()
        results = await _collect_stream(servicer.filter_by_person(req, ctx))
        ctx.abort.assert_called_once()
        assert results == []

    @pytest.mark.asyncio
    async def test_returns_empty_when_index_empty(self):
        idx = _make_faiss_index(size=0)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert results == []

    @pytest.mark.asyncio
    async def test_yields_one_result_per_unique_image(self):
        search_results = [("img_1", 0.95), ("img_2", 0.80)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert len(results) == 2

    @pytest.mark.asyncio
    async def test_deduplicates_same_image_multiple_faces(self):
        # Same image_id appears twice (two face embeddings in one photo)
        search_results = [("img_1", 0.95), ("img_1", 0.80)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert len(results) == 1

    @pytest.mark.asyncio
    async def test_keeps_highest_score_on_dedup(self):
        # img_1 appears with scores 0.95 and 0.80; best should win
        search_results = [("img_1", 0.95), ("img_1", 0.80)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert results[0].confidence == pytest.approx(0.95, abs=1e-4)

    @pytest.mark.asyncio
    async def test_results_sorted_by_confidence_desc(self):
        search_results = [("img_1", 0.60), ("img_2", 0.95), ("img_3", 0.75)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        confidences = [r.confidence for r in results]
        assert confidences == sorted(confidences, reverse=True)

    @pytest.mark.asyncio
    async def test_limit_applied(self):
        search_results = [(f"img_{i}", 1.0 - i * 0.05) for i in range(10)]
        idx = _make_faiss_index(size=10, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=3)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert len(results) == 3

    @pytest.mark.asyncio
    async def test_zero_limit_returns_all(self):
        search_results = [(f"img_{i}", 0.9 - i * 0.05) for i in range(5)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert len(results) == 5

    @pytest.mark.asyncio
    async def test_uses_default_min_confidence_when_zero(self):
        search_results = [("img_1", 0.9)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0, limit=0)
        await _collect_stream(servicer.filter_by_person(req, _make_context()))
        # FAISS search should have been called with cfg.face_tolerance
        from shared.config import cfg

        call_kwargs = idx.search.call_args[1]
        assert call_kwargs.get("min_score") == cfg.face_tolerance

    @pytest.mark.asyncio
    async def test_meta_store_queried_for_url_and_timestamp(self):
        search_results = [("img_1", 0.9)]
        meta = {"image_url": "http://cdn.example.com/img.jpg", "taken_at": 12345}
        idx = _make_faiss_index(size=5, search_results=search_results)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec(), meta=meta)
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert results[0].image_url == "http://cdn.example.com/img.jpg"
        assert results[0].taken_at == 12345

    @pytest.mark.asyncio
    async def test_missing_meta_uses_empty_url_zero_ts(self):
        search_results = [("img_1", 0.9)]
        idx = _make_faiss_index(size=5, search_results=search_results)
        meta_store = AsyncMock()
        meta_store.get = AsyncMock(return_value=None)  # no metadata
        servicer = QueryServicer(
            faiss_registry=_make_faiss_registry(idx),
            embedding_store=_make_embedding_store(_norm_vec()),
            image_meta_store=meta_store,
            status_store=_make_status_store(),
        )
        req = _make_request(event_id="evt_1", user_id="u1", min_confidence=0.0, limit=0)
        results = await _collect_stream(servicer.filter_by_person(req, _make_context()))
        assert results[0].image_url == ""
        assert results[0].taken_at == 0


# ─────────────────────────────────────────────────────────────────────────────
#  QueryServicer.filter_by_timestamp
# ─────────────────────────────────────────────────────────────────────────────


class TestFilterByTimestamp:
    @pytest.mark.asyncio
    async def test_yields_correct_count(self):
        ts_results = [("img_1", 1000), ("img_2", 2000)]
        idx = _make_faiss_index(ts_results=ts_results)
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=500, end_ts=3000, limit=0)
        results = await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        assert len(results) == 2

    @pytest.mark.asyncio
    async def test_confidence_is_one(self):
        ts_results = [("img_1", 1000)]
        idx = _make_faiss_index(ts_results=ts_results)
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=0, end_ts=9999, limit=0)
        results = await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        assert results[0].confidence == 1.0

    @pytest.mark.asyncio
    async def test_taken_at_propagated(self):
        ts_results = [("img_1", 54321)]
        idx = _make_faiss_index(ts_results=ts_results)
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=0, end_ts=99999, limit=0)
        results = await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        assert results[0].taken_at == 54321

    @pytest.mark.asyncio
    async def test_limit_applied(self):
        ts_results = [(f"img_{i}", i * 100) for i in range(10)]
        idx = _make_faiss_index(ts_results=ts_results)
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=0, end_ts=99999, limit=4)
        results = await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        assert len(results) == 4

    @pytest.mark.asyncio
    async def test_zero_limit_returns_all(self):
        ts_results = [(f"img_{i}", i * 100) for i in range(7)]
        idx = _make_faiss_index(ts_results=ts_results)
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=0, end_ts=99999, limit=0)
        results = await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        assert len(results) == 7

    @pytest.mark.asyncio
    async def test_empty_results(self):
        idx = _make_faiss_index(ts_results=[])
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=0, end_ts=9999, limit=0)
        results = await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        assert results == []

    @pytest.mark.asyncio
    async def test_calls_filter_by_timestamp_with_correct_range(self):
        idx = _make_faiss_index(ts_results=[])
        servicer, _ = _make_servicer(faiss_idx=idx)
        req = _make_request(event_id="evt_1", start_ts=1000, end_ts=9000, limit=0)
        await _collect_stream(servicer.filter_by_timestamp(req, _make_context()))
        idx.filter_by_timestamp.assert_called_once_with(start_ts=1000, end_ts=9000)


# ─────────────────────────────────────────────────────────────────────────────
#  QueryServicer.filter_combined
# ─────────────────────────────────────────────────────────────────────────────


class TestFilterCombined:
    @pytest.mark.asyncio
    async def test_aborts_when_no_embedding(self):
        servicer, _ = _make_servicer(embedding=None)
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=0
        )
        ctx = _make_context()
        results = await _collect_stream(servicer.filter_combined(req, ctx))
        ctx.abort.assert_called_once()
        assert results == []

    @pytest.mark.asyncio
    async def test_returns_empty_when_index_empty(self):
        idx = _make_faiss_index(size=0)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=0
        )
        results = await _collect_stream(servicer.filter_combined(req, _make_context()))
        assert results == []

    @pytest.mark.asyncio
    async def test_yields_correct_count(self):
        ts_search = [("img_1", 0.9, 1000), ("img_2", 0.7, 2000)]
        idx = _make_faiss_index(size=5, ts_search_results=ts_search)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=0
        )
        results = await _collect_stream(servicer.filter_combined(req, _make_context()))
        assert len(results) == 2

    @pytest.mark.asyncio
    async def test_deduplicates_same_image(self):
        ts_search = [("img_1", 0.95, 1000), ("img_1", 0.80, 1000)]
        idx = _make_faiss_index(size=5, ts_search_results=ts_search)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=0
        )
        results = await _collect_stream(servicer.filter_combined(req, _make_context()))
        assert len(results) == 1

    @pytest.mark.asyncio
    async def test_keeps_best_score_on_dedup(self):
        ts_search = [("img_1", 0.95, 1000), ("img_1", 0.80, 1000)]
        idx = _make_faiss_index(size=5, ts_search_results=ts_search)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=0
        )
        results = await _collect_stream(servicer.filter_combined(req, _make_context()))
        assert results[0].confidence == pytest.approx(0.95, abs=1e-4)

    @pytest.mark.asyncio
    async def test_sorted_by_confidence_desc(self):
        ts_search = [("img_1", 0.6, 100), ("img_2", 0.9, 200), ("img_3", 0.75, 300)]
        idx = _make_faiss_index(size=5, ts_search_results=ts_search)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=0
        )
        results = await _collect_stream(servicer.filter_combined(req, _make_context()))
        confs = [r.confidence for r in results]
        assert confs == sorted(confs, reverse=True)

    @pytest.mark.asyncio
    async def test_limit_applied(self):
        ts_search = [(f"img_{i}", 0.9 - i * 0.05, i * 100) for i in range(8)]
        idx = _make_faiss_index(size=8, ts_search_results=ts_search)
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.0, limit=3
        )
        results = await _collect_stream(servicer.filter_combined(req, _make_context()))
        assert len(results) == 3

    @pytest.mark.asyncio
    async def test_passes_ts_range_to_search(self):
        idx = _make_faiss_index(size=5, ts_search_results=[])
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=1000, end_ts=9000, min_confidence=0.4, limit=0
        )
        await _collect_stream(servicer.filter_combined(req, _make_context()))
        call_kwargs = idx.search_with_timestamp.call_args[1]
        assert call_kwargs["start_ts"] == 1000
        assert call_kwargs["end_ts"] == 9000

    @pytest.mark.asyncio
    async def test_passes_min_confidence_to_search(self):
        idx = _make_faiss_index(size=5, ts_search_results=[])
        servicer, _ = _make_servicer(faiss_idx=idx, embedding=_norm_vec())
        req = _make_request(
            event_id="evt_1", user_id="u1", start_ts=0, end_ts=9999, min_confidence=0.7, limit=0
        )
        await _collect_stream(servicer.filter_combined(req, _make_context()))
        call_kwargs = idx.search_with_timestamp.call_args[1]
        assert call_kwargs["min_score"] == pytest.approx(0.7, abs=1e-4)
