import asyncio
from concurrent.futures import ThreadPoolExecutor
import json
import os
import sys
from unittest.mock import AsyncMock, MagicMock, patch

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from indexer.consumer import (
    FetchResult,
    ImageFetcher,
    ImageIndexer,
    _chunk,
    _process_image_batch_in_worker,
)

# Helpers


def _tiny_jpeg() -> bytes:
    """Generate a valid 8x8 JPEG in-memory."""
    import cv2

    img = np.zeros((8, 8, 3), dtype=np.uint8)
    _, buf = cv2.imencode(".jpg", img)
    return buf.tobytes()


def _norm_vec(dim=128, seed=0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


def _make_kafka_producer() -> AsyncMock:
    prod = AsyncMock()
    prod.send = AsyncMock()
    return prod


def _make_kafka_consumer(messages=None) -> AsyncMock:
    cons = AsyncMock()
    cons.commit = AsyncMock()
    return cons


def _make_faiss_registry(event_indices=None) -> tuple[AsyncMock, AsyncMock]:
    """Returns a mock FaissIndexRegistry."""
    registry = AsyncMock()
    idx = AsyncMock()
    idx.size = 10
    idx.add_batch = AsyncMock()
    registry.get = AsyncMock(return_value=idx)
    registry.persist = AsyncMock()
    return registry, idx


def _make_status_store() -> AsyncMock:
    s = AsyncMock()
    s.increment_indexed = AsyncMock()
    s.increment_failed = AsyncMock()
    return s


def _make_meta_store() -> AsyncMock:
    m = AsyncMock()
    m.save = AsyncMock()
    return m


#  FetchResult


class TestFetchResult:
    def test_ok_true_when_data_present(self):
        r = FetchResult(image_id="i", event_id="e", image_url="u", data=b"bytes")
        assert r.ok is True

    def test_ok_false_when_data_none(self):
        r = FetchResult(image_id="i", event_id="e", image_url="u", data=None)
        assert r.ok is False

    def test_ok_false_on_empty_bytes(self):
        # empty bytes still means something was fetched
        r = FetchResult(image_id="i", event_id="e", image_url="u", data=b"")
        assert r.ok is True  # data is not None

    def test_default_error_is_empty_string(self):
        r = FetchResult(image_id="i", event_id="e", image_url="u", data=b"x")
        assert r.error == ""

    def test_error_stored(self):
        r = FetchResult(image_id="i", event_id="e", image_url="u", data=None, error="timeout")
        assert r.error == "timeout"

    def test_fields_accessible(self):
        r = FetchResult(image_id="img_1", event_id="evt_1", image_url="http://x", data=b"d")
        assert r.image_id == "img_1"
        assert r.event_id == "evt_1"
        assert r.image_url == "http://x"


#  _chunk


class TestChunk:
    def test_chunks_evenly(self):
        result = list(_chunk([1, 2, 3, 4, 5, 6], 2))
        assert result == [[1, 2], [3, 4], [5, 6]]

    def test_chunks_with_remainder(self):
        result = list(_chunk([1, 2, 3, 4, 5], 2))
        assert result == [[1, 2], [3, 4], [5]]

    def test_chunk_size_larger_than_list(self):
        result = list(_chunk([1, 2, 3], 10))
        assert result == [[1, 2, 3]]

    def test_empty_list(self):
        result = list(_chunk([], 5))
        assert result == []

    def test_chunk_size_one(self):
        result = list(_chunk([10, 20, 30], 1))
        assert result == [[10], [20], [30]]

    def test_all_items_preserved(self):
        lst = list(range(50))
        chunks = list(_chunk(lst, 7))
        flat = [x for chunk in chunks for x in chunk]
        assert flat == lst

    def test_no_empty_chunks(self):
        chunks = list(_chunk([1, 2, 3, 4], 2))
        assert all(len(c) > 0 for c in chunks)


#  _process_image_batch_in_worker


class TestProcessImageBatchInWorker:
    """Mocks the face model so no dlib/CV runtime is needed."""

    def _run(self, items, mock_faces=None, decode_raises=False):
        """Helper: run _process_image_batch_in_worker with mocked face model."""
        from shared.face_model import DetectedFace

        if mock_faces is None:
            face = DetectedFace(
                embedding=_norm_vec(128),
                bbox=(10, 90, 80, 20),
                confidence=0.99,
            )
            mock_faces = [face]

        mock_model = MagicMock()
        mock_model.get_embeddings.return_value = mock_faces

        with (
            patch("indexer.consumer.load_model", return_value=mock_model),
            patch(
                "indexer.consumer.decode_image",
                side_effect=ValueError("bad")
                if decode_raises
                else lambda b: np.zeros((8, 8, 3), dtype=np.uint8),
            ),
            patch("indexer.consumer.resize_if_needed", side_effect=lambda img, **_: img),
            patch("indexer.consumer.extract_taken_at", return_value=1234),
        ):
            return _process_image_batch_in_worker(items, "face_recognition")

    def test_returns_list_of_results(self):
        items = [(b"img_bytes", "img_1", "evt_1")]
        results = self._run(items)
        assert isinstance(results, list)
        assert len(results) == 1

    def test_success_result_has_correct_fields(self):
        items = [(b"img_bytes", "img_1", "evt_1")]
        result = self._run(items)[0]
        assert result["image_id"] == "img_1"
        assert result["event_id"] == "evt_1"
        assert result["success"] is True
        assert "embeddings" in result
        assert "face_count" in result
        assert "taken_at" in result

    def test_one_face_detected(self):
        items = [(b"img_bytes", "img_1", "evt_1")]
        result = self._run(items)[0]
        assert result["face_count"] == 1
        assert len(result["embeddings"]) == 1

    def test_multiple_faces_detected(self):
        from shared.face_model import DetectedFace

        faces = [DetectedFace(_norm_vec(128, i), (0, 50, 50, 0), 0.9) for i in range(3)]
        items = [(b"img_bytes", "img_1", "evt_1")]
        result = self._run(items, mock_faces=faces)[0]
        assert result["face_count"] == 3
        assert len(result["embeddings"]) == 3

    def test_no_face_detected(self):
        items = [(b"img_bytes", "img_1", "evt_1")]
        result = self._run(items, mock_faces=[])[0]
        assert result["success"] is True
        assert result["face_count"] == 0
        assert result["embeddings"] == []

    def test_decode_error_sets_success_false(self):
        items = [(b"bad_bytes", "img_1", "evt_1")]
        result = self._run(items, decode_raises=True)[0]
        assert result["success"] is False
        assert result["error"] != ""
        assert result["embeddings"] == []

    def test_multiple_items_processed(self):
        items = [(b"img_bytes", f"img_{i}", f"evt_{i}") for i in range(5)]
        results = self._run(items)
        assert len(results) == 5
        for i, res in enumerate(results):
            assert res["image_id"] == f"img_{i}"

    def test_embeddings_are_lists_of_floats(self):
        items = [(b"img_bytes", "img_1", "evt_1")]
        result = self._run(items)[0]
        assert isinstance(result["embeddings"][0], list)
        assert all(isinstance(x, float) for x in result["embeddings"][0])

    def test_taken_at_propagated(self):
        items = [(b"img_bytes", "img_1", "evt_1")]
        result = self._run(items)[0]
        assert result["taken_at"] == 1234


#  ImageFetcher


class TestImageFetcher:
    @pytest.mark.asyncio
    async def test_start_creates_session(self):
        fetcher = ImageFetcher(concurrency=2, timeout=5)
        with patch("aiohttp.ClientSession") as MockSession, patch("aiohttp.TCPConnector"):
            MockSession.return_value = MagicMock()
            await fetcher.start()
            assert fetcher._session is not None

    @pytest.mark.asyncio
    async def test_stop_closes_session(self):
        fetcher = ImageFetcher()
        session_mock = AsyncMock()
        fetcher._session = session_mock
        await fetcher.stop()
        session_mock.close.assert_called_once()

    @pytest.mark.asyncio
    async def test_stop_when_session_none_does_not_raise(self):
        fetcher = ImageFetcher()
        fetcher._session = None
        await fetcher.stop()  # should not raise

    @pytest.mark.asyncio
    async def test_fetch_batch_returns_correct_count(self):
        fetcher = ImageFetcher()
        items = [
            {
                "image_id": f"img_{i}",
                "event_id": "evt_1",
                "image_url": f"http://example.com/img_{i}",
            }
            for i in range(3)
        ]

        # Patch _fetch_one to return success
        async def _fake_fetch(item):
            return FetchResult(
                image_id=item["image_id"],
                event_id=item["event_id"],
                image_url=item["image_url"],
                data=b"fake_image_data",
            )

        fetcher._fetch_one = _fake_fetch
        results = await fetcher.fetch_batch(items)
        assert len(results) == 3

    @pytest.mark.asyncio
    async def test_fetch_batch_empty_input(self):
        fetcher = ImageFetcher()
        results = await fetcher.fetch_batch([])
        assert results == []

    @pytest.mark.asyncio
    async def test_fetch_one_http_error_returns_failed_result(self):
        fetcher = ImageFetcher()
        # Mock session with 404 response
        resp_mock = AsyncMock()
        resp_mock.status = 404
        resp_mock.__aenter__ = AsyncMock(return_value=resp_mock)
        resp_mock.__aexit__ = AsyncMock(return_value=False)

        session_mock = AsyncMock()
        session_mock.get = MagicMock(return_value=resp_mock)
        fetcher._session = session_mock
        fetcher._max_size = 10 * 1024 * 1024

        item = {"image_id": "img_1", "event_id": "evt_1", "image_url": "http://bad.url/img.jpg"}
        result = await fetcher._fetch_one(item)
        assert result.ok is False
        assert "404" in result.error

    @pytest.mark.asyncio
    async def test_fetch_one_timeout_returns_failed_result(self):
        fetcher = ImageFetcher()
        session_mock = AsyncMock()
        session_mock.get = MagicMock(side_effect=TimeoutError())
        fetcher._session = session_mock
        fetcher._sem = asyncio.Semaphore(1)
        fetcher._max_size = 10 * 1024 * 1024

        item = {"image_id": "img_1", "event_id": "evt_1", "image_url": "http://slow.url/img.jpg"}
        result = await fetcher._fetch_one(item)
        assert result.ok is False
        assert result.error == "timeout"

    @pytest.mark.asyncio
    async def test_fetch_one_oversized_returns_failed(self):
        fetcher = ImageFetcher()
        fetcher._max_size = 10  # 10 bytes max

        async def _big_chunks():
            yield b"A" * 100

        resp_mock = MagicMock()
        resp_mock.status = 200
        resp_mock.content.iter_chunked = MagicMock(return_value=_big_chunks())
        resp_mock.__aenter__ = AsyncMock(return_value=resp_mock)
        resp_mock.__aexit__ = AsyncMock(return_value=False)

        session_mock = MagicMock()
        session_mock.get = MagicMock(return_value=resp_mock)
        fetcher._session = session_mock
        fetcher._sem = asyncio.Semaphore(1)

        item = {"image_id": "img_1", "event_id": "evt_1", "image_url": "http://big.url/img.jpg"}
        result = await fetcher._fetch_one(item)
        assert result.ok is False
        assert result.error == "image_too_large"

    @pytest.mark.asyncio
    async def test_fetch_one_success_joins_chunks(self):
        fetcher = ImageFetcher()
        fetcher._max_size = 10 * 1024 * 1024

        async def _chunks():
            yield b"chunk1"
            yield b"chunk2"

        resp_mock = MagicMock()
        resp_mock.status = 200
        resp_mock.content.iter_chunked = MagicMock(return_value=_chunks())
        resp_mock.__aenter__ = AsyncMock(return_value=resp_mock)
        resp_mock.__aexit__ = AsyncMock(return_value=False)

        session_mock = MagicMock()
        session_mock.get = MagicMock(return_value=resp_mock)
        fetcher._session = session_mock
        fetcher._sem = asyncio.Semaphore(1)

        item = {"image_id": "img_1", "event_id": "evt_1", "image_url": "http://ok.url/img.jpg"}
        result = await fetcher._fetch_one(item)
        assert result.ok is True
        assert result.data == b"chunk1chunk2"

    @pytest.mark.asyncio
    async def test_fetch_one_generic_exception_returns_failed(self):
        fetcher = ImageFetcher()
        session_mock = AsyncMock()
        session_mock.get = MagicMock(side_effect=RuntimeError("connection refused"))
        fetcher._session = session_mock
        fetcher._sem = asyncio.Semaphore(1)
        fetcher._max_size = 10 * 1024 * 1024

        item = {"image_id": "img_1", "event_id": "evt_1", "image_url": "http://dead.url"}
        result = await fetcher._fetch_one(item)
        assert result.ok is False
        assert "connection refused" in result.error


#  ImageIndexer._publish_indexed / _publish_failed


class TestImageIndexerPublish:
    def _make_indexer(self):
        consumer = _make_kafka_consumer()
        producer = _make_kafka_producer()
        faiss_reg, _ = _make_faiss_registry()
        status_store = _make_status_store()
        meta_store = _make_meta_store()
        fetcher = MagicMock()

        # HACK: Since MagicMock cannot be pickled, we use ThreadPoolExecutor instead here to help the test pass
        #    This doesn't mean that the code will crash in prod, it will only crash here
        executor = ThreadPoolExecutor(max_workers=1)
        indexer = ImageIndexer(
            consumer=consumer,
            producer=producer,
            faiss_registry=faiss_reg,
            status_store=status_store,
            image_meta_store=meta_store,
            fetcher=fetcher,
            executor=executor,
        )
        return indexer, producer

    @pytest.mark.asyncio
    async def test_publish_indexed_sends_to_correct_topic(self):
        indexer, producer = self._make_indexer()
        await indexer._publish_indexed("evt_1", "img_1", "http://url", 1234, 2)
        call_args = producer.send.call_args[0]
        from shared.config import cfg

        assert call_args[0] == cfg.topic_image_indexed

    @pytest.mark.asyncio
    async def test_publish_indexed_encodes_event_id_as_key(self):
        indexer, producer = self._make_indexer()
        await indexer._publish_indexed("evt_1", "img_1", "url", 0, 0)
        _, kwargs = producer.send.call_args
        assert kwargs["key"] == b"evt_1"

    @pytest.mark.asyncio
    async def test_publish_indexed_payload_contains_required_fields(self):
        indexer, producer = self._make_indexer()
        await indexer._publish_indexed("evt_1", "img_1", "http://url", 5000, 3)
        _, kwargs = producer.send.call_args
        payload = json.loads(kwargs["value"])
        assert payload["event"] == "image_indexed"
        assert payload["event_id"] == "evt_1"
        assert payload["image_id"] == "img_1"
        assert payload["image_url"] == "http://url"
        assert payload["taken_at"] == 5000
        assert payload["face_count"] == 3
        assert "timestamp" in payload

    @pytest.mark.asyncio
    async def test_publish_failed_sends_to_dlq_topic(self):
        indexer, producer = self._make_indexer()
        await indexer._publish_failed("evt_1", "img_bad", "timeout")
        call_args = producer.send.call_args[0]
        from shared.config import cfg

        assert call_args[0] == cfg.topic_index_dlq

    @pytest.mark.asyncio
    async def test_publish_failed_payload_has_error(self):
        indexer, producer = self._make_indexer()
        await indexer._publish_failed("evt_1", "img_bad", "http_404")
        _, kwargs = producer.send.call_args
        payload = json.loads(kwargs["value"])
        assert payload["error"] == "http_404"
        assert payload["event"] == "image_index_failed"
        assert payload["image_id"] == "img_bad"


class TestImageIndexerProcessBatch:
    def _make_indexer(self, fetcher_results=None):
        consumer = _make_kafka_consumer()
        producer = _make_kafka_producer()
        faiss_reg, faiss_idx = _make_faiss_registry()
        status_store = _make_status_store()
        meta_store = _make_meta_store()

        fetcher = AsyncMock()
        if fetcher_results is not None:
            fetcher.fetch_batch = AsyncMock(return_value=fetcher_results)
        else:
            fetcher.fetch_batch = AsyncMock(return_value=[])

        # HACK: Since MagicMock cannot be pickled, we use ThreadPoolExecutor instead here to help the test pass
        #    This doesn't mean that the code will crash in prod, it will only crash here
        executor = ThreadPoolExecutor(max_workers=1)
        indexer = ImageIndexer(
            consumer=consumer,
            producer=producer,
            faiss_registry=faiss_reg,
            status_store=status_store,
            image_meta_store=meta_store,
            fetcher=fetcher,
            executor=executor,  # pyright: ignore[reportArgumentType]
        )
        return indexer, consumer, producer, faiss_idx, status_store, meta_store

    @pytest.mark.asyncio
    async def test_empty_batch_commits_and_returns(self):
        indexer, consumer, *_ = self._make_indexer()
        await indexer._process_batch([])
        consumer.commit.assert_not_called()  # returns before commit when empty

    @pytest.mark.asyncio
    async def test_all_fetch_failures_commits_offsets(self):
        failed = [FetchResult("img_1", "evt_1", "url", data=None, error="timeout")]
        indexer, consumer, *_ = self._make_indexer(fetcher_results=failed)
        messages = [{"event_id": "evt_1", "image_id": "img_1", "image_url": "url"}]
        with patch("indexer.consumer._process_image_batch_in_worker", return_value=[]):
            await indexer._process_batch(messages)
        consumer.commit.assert_called_once()

    @pytest.mark.asyncio
    async def test_failed_fetch_increments_failed_counter(self):
        failed = [FetchResult("img_1", "evt_1", "url", data=None, error="timeout")]

        indexer, _, _, _, status_store, _ = self._make_indexer(fetcher_results=failed)
        messages = [{"event_id": "evt_1", "image_id": "img_1", "image_url": "url"}]

        with patch("indexer.consumer._process_image_batch_in_worker", return_value=[]):
            await indexer._process_batch(messages)

        status_store.increment_failed.assert_called_once_with("evt_1")

    @pytest.mark.asyncio
    async def test_successful_batch_updates_meta_store(self):
        ok = [FetchResult("img_1", "evt_1", "http://url/img.jpg", data=_tiny_jpeg())]
        detection_result = [
            {
                "image_id": "img_1",
                "event_id": "evt_1",
                "success": True,
                "embeddings": [_norm_vec(128).tolist()],
                "face_count": 1,
                "taken_at": 9999,
                "error": "",
            }
        ]
        indexer, _, _, _, _, meta_store = self._make_indexer(fetcher_results=ok)
        messages = [{"event_id": "evt_1", "image_id": "img_1", "image_url": "http://url/img.jpg"}]

        with patch(
            "indexer.consumer._process_image_batch_in_worker", return_value=detection_result
        ):
            await indexer._process_batch(messages)

        meta_store.save.assert_called_once()
        _, kwargs = meta_store.save.call_args
        assert kwargs["image_id"] == "img_1" or meta_store.save.call_args[0][1] == "img_1"

    @pytest.mark.asyncio
    async def test_successful_batch_calls_faiss_add_batch(self):
        ok = [FetchResult("img_1", "evt_1", "http://url", data=_tiny_jpeg())]
        detection_result = [
            {
                "image_id": "img_1",
                "event_id": "evt_1",
                "success": True,
                "embeddings": [_norm_vec(128).tolist()],
                "face_count": 1,
                "taken_at": 0,
                "error": "",
            }
        ]
        indexer, _, _, faiss_idx, _, _ = self._make_indexer(fetcher_results=ok)
        messages = [{"event_id": "evt_1", "image_id": "img_1", "image_url": "http://url"}]

        with patch(
            "indexer.consumer._process_image_batch_in_worker", return_value=detection_result
        ):
            await indexer._process_batch(messages)

        faiss_idx.add_batch.assert_called_once()

    @pytest.mark.asyncio
    async def test_failed_detection_increments_failed_store(self):
        ok = [FetchResult("img_1", "evt_1", "http://url", data=_tiny_jpeg())]
        detection_result = [
            {
                "image_id": "img_1",
                "event_id": "evt_1",
                "success": False,
                "embeddings": [],
                "face_count": 0,
                "taken_at": 0,
                "error": "decode_failed",
            }
        ]
        indexer, _, _, _, status_store, _ = self._make_indexer(fetcher_results=ok)
        messages = [{"event_id": "evt_1", "image_id": "img_1", "image_url": "http://url"}]

        with patch(
            "indexer.consumer._process_image_batch_in_worker", return_value=detection_result
        ):
            await indexer._process_batch(messages)

        status_store.increment_failed.assert_called_once()

    @pytest.mark.asyncio
    async def test_commit_always_called_at_end(self):
        ok = [FetchResult("img_1", "evt_1", "http://url", data=_tiny_jpeg())]
        detection_result = [
            {
                "image_id": "img_1",
                "event_id": "evt_1",
                "success": True,
                "embeddings": [_norm_vec(128).tolist()],
                "face_count": 1,
                "taken_at": 0,
                "error": "",
            }
        ]
        indexer, consumer, *_ = self._make_indexer(fetcher_results=ok)
        messages = [{"event_id": "evt_1", "image_id": "img_1", "image_url": "http://url"}]

        with patch(
            "indexer.consumer._process_image_batch_in_worker", return_value=detection_result
        ):
            await indexer._process_batch(messages)

        consumer.commit.assert_called_once()

    @pytest.mark.asyncio
    async def test_faiss_persisted_after_persist_threshold(self):
        ok = [
            FetchResult(f"img_{i}", "evt_1", f"http://url/{i}", data=_tiny_jpeg()) for i in range(5)
        ]
        detection_results = [
            {
                "image_id": f"img_{i}",
                "event_id": "evt_1",
                "success": True,
                "embeddings": [_norm_vec(128, i).tolist()],
                "face_count": 1,
                "taken_at": 0,
                "error": "",
            }
            for i in range(5)
        ]

        indexer, _, _, _, _, _ = self._make_indexer(fetcher_results=ok)
        indexer.PERSIST_EVERY_N = 5  # trigger after 5
        messages = [
            {"event_id": "evt_1", "image_id": f"img_{i}", "image_url": f"url_{i}"} for i in range(5)
        ]

        with patch(
            "indexer.consumer._process_image_batch_in_worker", return_value=detection_results
        ):
            await indexer._process_batch(messages)

        indexer._faiss.persist.assert_called_once_with("evt_1")
