"""
tests/test_embedding_server.py

Full coverage for embedding/server.py:
  - _extract_embedding_in_process
  - _make_register_response / _make_delete_response / _make_health_response
  - EmbeddingServicer: register_face, update_face, _register, DeleteFace, health

All heavy dependencies (face model, Kafka, Redis) are mocked.
"""

from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor
import json
import os
import sys
from unittest.mock import AsyncMock, MagicMock, patch

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from embedding.server import (
    EmbeddingServicer,
    _extract_embedding_in_process,
    _make_delete_response,
    _make_health_response,
    _make_register_response,
)

# ── Helpers ───────────────────────────────────────────────────────────────────


def _norm_vec(dim=128, seed=0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


def _tiny_jpeg() -> bytes:
    import cv2

    img = np.zeros((8, 8, 3), dtype=np.uint8)
    _, buf = cv2.imencode(".jpg", img)
    return buf.tobytes()


def _make_store():
    store = AsyncMock()
    store.save_embedding = AsyncMock()
    store.delete_embedding = AsyncMock(return_value=True)
    return store


def _make_producer():
    prod = AsyncMock()
    prod.send = AsyncMock()
    return prod


def _make_executor():
    return ThreadPoolExecutor(max_workers=1)


def _make_servicer():
    return EmbeddingServicer(
        embedding_store=_make_store(),
        executor=_make_executor(),
        producer=_make_producer(),
    )


def _make_request(user_id="user_1", image_data=None) -> MagicMock:
    req = MagicMock()
    req.user_id = user_id
    req.image_data = image_data or _tiny_jpeg()
    return req


def _make_context():
    ctx = AsyncMock()
    ctx.abort = AsyncMock()
    return ctx


class TestResponseFactories:
    def test_make_register_response_fields(self):
        r = _make_register_response(success=True, user_id="u1", face_count=1, error="")
        assert r.success is True
        assert r.user_id == "u1"
        assert r.face_count == 1
        assert r.error == ""

    def test_make_register_response_failure(self):
        r = _make_register_response(success=False, user_id="u1", face_count=0, error="no_face")
        assert r.success is False
        assert r.error == "no_face"

    def test_make_delete_response_success(self):
        r = _make_delete_response(success=True, error="")
        assert r.success is True
        assert r.error == ""

    def test_make_delete_response_not_found(self):
        r = _make_delete_response(success=False, error="not_found")
        assert r.success is False
        assert r.error == "not_found"

    def test_make_health_response(self):
        r = _make_health_response(healthy=True, version="1.0.0", message="ok")
        assert r.healthy is True
        assert r.version == "1.0.0"
        assert r.message == "ok"


class TestExtractEmbeddingInProcess:
    """Runs synchronously — no asyncio needed."""

    def _run(self, faces=None, decode_raises=False, model_name="face_recognition"):
        from shared.face_model import DetectedFace

        if faces is None:
            faces = [DetectedFace(_norm_vec(128), (10, 90, 80, 20), 0.99)]
        mock_model = MagicMock()
        mock_model.get_embeddings.return_value = faces
        with (
            patch("embedding.server.load_model", return_value=mock_model),
            patch(
                "embedding.server.decode_image",
                side_effect=ValueError("bad")
                if decode_raises
                else lambda _: np.zeros((8, 8, 3), dtype=np.uint8),
            ),
            patch("embedding.server.resize_if_needed", side_effect=lambda img, **_: img),
        ):
            return _extract_embedding_in_process(b"fake_bytes", model_name)

    def test_returns_dict(self):
        result = self._run()
        assert isinstance(result, dict)

    def test_success_true_when_face_found(self):
        result = self._run()
        assert result["success"] is True

    def test_embedding_is_list_of_floats(self):
        result = self._run()
        assert isinstance(result["embedding"], list)
        assert all(isinstance(x, float) for x in result["embedding"])

    def test_face_count_correct(self):
        from shared.face_model import DetectedFace

        faces = [DetectedFace(_norm_vec(128, i), (0, 50, 50, 0), 0.9) for i in range(3)]
        result = self._run(faces=faces)
        assert result["face_count"] == 3

    def test_no_face_returns_failure(self):
        result = self._run(faces=[])
        assert result["success"] is False
        assert result["error"] == "no_face_detected"

    def test_decode_error_returns_failure(self):
        result = self._run(decode_raises=True)
        assert result["success"] is False
        assert result["error"] != ""
        assert result["embedding"] is None

    def test_selects_largest_face_when_multiple(self):
        """When multiple faces, the one with the largest bbox area should win."""
        from shared.face_model import DetectedFace

        small = DetectedFace(_norm_vec(128, 0), (10, 20, 20, 10), 0.9)  # 10x10 = 100
        large = DetectedFace(_norm_vec(128, 1), (0, 100, 100, 0), 0.9)  # 100x100 = 10000
        result = self._run(faces=[small, large])
        expected = large.embedding.tolist()
        assert np.allclose(result["embedding"], expected, atol=1e-5)

    def test_error_is_empty_on_success(self):
        result = self._run()
        assert result["error"] == ""

    def test_face_count_zero_on_no_face(self):
        result = self._run(faces=[])
        assert result["face_count"] == 0


class TestEmbeddingServicer:
    # ── health ─────────────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_health_returns_healthy(self):
        servicer = _make_servicer()
        resp = await servicer.health(MagicMock(), _make_context())
        assert resp.healthy is True

    @pytest.mark.asyncio
    async def test_health_returns_version(self):
        servicer = _make_servicer()
        resp = await servicer.health(MagicMock(), _make_context())
        assert resp.version == "1.0.0"

    @pytest.mark.asyncio
    async def test_health_message_is_ok(self):
        servicer = _make_servicer()
        resp = await servicer.health(MagicMock(), _make_context())
        assert resp.message == "ok"

    # ── register_face (delegates to _register) ─────────────────────────────────

    @pytest.mark.asyncio
    async def test_register_face_calls_register(self):
        servicer = _make_servicer()
        servicer._register = AsyncMock(
            return_value=_make_register_response(success=True, user_id="u1", face_count=1, error="")
        )
        req = _make_request("u1")
        await servicer.register_face(req, _make_context())
        servicer._register.assert_called_once()

    @pytest.mark.asyncio
    async def test_update_face_calls_register(self):
        servicer = _make_servicer()
        servicer._register = AsyncMock(
            return_value=_make_register_response(success=True, user_id="u1", face_count=1, error="")
        )
        req = _make_request("u1")
        await servicer.update_face(req, _make_context())
        servicer._register.assert_called_once()

    # ── _register ─────────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_register_aborts_on_missing_user_id(self):
        servicer = _make_servicer()
        req = _make_request(user_id="", image_data=_tiny_jpeg())
        ctx = _make_context()
        await servicer._register(req, ctx)
        ctx.abort.assert_called_once()

    @pytest.mark.asyncio
    async def test_register_aborts_on_empty_image_data(self):
        servicer = _make_servicer()
        req = _make_request(user_id="u1", image_data=b"")
        ctx = _make_context()
        # Patch the check: empty image_data is falsy
        req.image_data = b""
        await servicer._register(req, ctx)
        ctx.abort.assert_called_once()

    @pytest.mark.asyncio
    async def test_register_success_saves_embedding(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        success_result = {
            "success": True,
            "embedding": _norm_vec(128).tolist(),
            "face_count": 1,
            "error": "",
        }
        with patch("embedding.server._extract_embedding_in_process", return_value=success_result):
            req = _make_request("u1", _tiny_jpeg())
            await servicer._register(req, _make_context())

        store.save_embedding.assert_called_once()
        call_kwargs = store.save_embedding.call_args
        assert call_kwargs[1]["user_id"] == "u1" or call_kwargs[0][0] == "u1"

    @pytest.mark.asyncio
    async def test_register_success_publishes_to_kafka(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        success_result = {
            "success": True,
            "embedding": _norm_vec(128).tolist(),
            "face_count": 1,
            "error": "",
        }
        with patch("embedding.server._extract_embedding_in_process", return_value=success_result):
            req = _make_request("u1", _tiny_jpeg())
            await servicer._register(req, _make_context())

        producer.send.assert_called_once()
        call_args = producer.send.call_args
        from shared.config import cfg

        assert call_args[0][0] == cfg.topic_face_register

    @pytest.mark.asyncio
    async def test_register_success_payload_has_event_registered(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        success_result = {
            "success": True,
            "embedding": _norm_vec(128).tolist(),
            "face_count": 1,
            "error": "",
        }
        with patch("embedding.server._extract_embedding_in_process", return_value=success_result):
            await servicer._register(_make_request("u1"), _make_context())

        _, kwargs = producer.send.call_args
        payload = json.loads(kwargs["value"])
        assert payload["event"] == "face_registered"
        assert payload["user_id"] == "u1"

    @pytest.mark.asyncio
    async def test_register_failure_returns_failure_response(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        fail_result = {
            "success": False,
            "embedding": None,
            "face_count": 0,
            "error": "no_face_detected",
        }
        with patch("embedding.server._extract_embedding_in_process", return_value=fail_result):
            resp = await servicer._register(_make_request("u1"), _make_context())

        assert resp is not None
        assert resp.success is False
        assert resp.error == "no_face_detected"

    @pytest.mark.asyncio
    async def test_register_failure_does_not_save_embedding(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        fail_result = {
            "success": False,
            "embedding": None,
            "face_count": 0,
            "error": "no_face_detected",
        }
        with patch("embedding.server._extract_embedding_in_process", return_value=fail_result):
            await servicer._register(_make_request("u1"), _make_context())

        store.save_embedding.assert_not_called()

    # ── DeleteFace ────────────────────────────────────────────────────────────

    @pytest.mark.asyncio
    async def test_delete_face_calls_store_delete(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        req = MagicMock()
        req.user_id = "u1"
        await servicer.delete_face(req, _make_context())
        store.delete_embedding.assert_called_once_with("u1")

    @pytest.mark.asyncio
    async def test_delete_face_publishes_deleted_event(self):
        store = _make_store()
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        req = MagicMock()
        req.user_id = "u1"
        await servicer.delete_face(req, _make_context())

        producer.send.assert_called_once()
        _, kwargs = producer.send.call_args
        payload = json.loads(kwargs["value"])
        assert payload["event"] == "face_deleted"
        assert payload["user_id"] == "u1"

    @pytest.mark.asyncio
    async def test_delete_face_success_response(self):
        store = _make_store()
        store.delete_embedding = AsyncMock(return_value=True)
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        req = MagicMock()
        req.user_id = "u1"
        resp = await servicer.delete_face(req, _make_context())
        assert resp.success is True
        assert resp.error == ""

    @pytest.mark.asyncio
    async def test_delete_face_not_found_response(self):
        store = _make_store()
        store.delete_embedding = AsyncMock(return_value=False)
        producer = _make_producer()
        servicer = EmbeddingServicer(store, _make_executor(), producer)

        req = MagicMock()
        req.user_id = "ghost"
        resp = await servicer.delete_face(req, _make_context())
        assert resp.success is False
        assert resp.error == "not_found"
