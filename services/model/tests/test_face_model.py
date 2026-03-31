"""
tests/test_face_model.py

Full coverage for shared/face_model.py:
  - _is_bgr
  - decode_image
  - resize_if_needed
  - load_model  (factory)
  - FaceRecognitionModel.compare
  - FaceRecognitionModel.embedding_dim
  - FaceRecognitionModel.get_embeddings  (mocked — no dlib needed)
  - InsightFaceModel import error path
  - DetectedFace dataclass

Uses mocking for the dlib/face_recognition library so the suite runs
without the heavy C++ dependencies installed.
"""

from __future__ import annotations

import os
import sys
from unittest.mock import MagicMock, patch

import numpy as np
import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from shared.face_model import (
    DetectedFace,
    FaceRecognitionModel,
    InsightFaceModel,
    _is_bgr,
    decode_image,
    load_model,
    resize_if_needed,
)

# ── Fixtures ──────────────────────────────────────────────────────────────────


def _solid_image(h: int, w: int, b: int, g: int, r: int) -> np.ndarray:
    """Create a solid-colour BGR image as OpenCV would return."""
    img = np.zeros((h, w, 3), dtype=np.uint8)
    img[:, :, 0] = b
    img[:, :, 1] = g
    img[:, :, 2] = r
    return img


def _random_image(h: int = 100, w: int = 100) -> np.ndarray:
    rng = np.random.RandomState(0)
    return rng.randint(0, 256, (h, w, 3), dtype=np.uint8)


def _normalized_vec(dim: int, seed: int = 0) -> np.ndarray:
    rng = np.random.RandomState(seed)
    v = rng.randn(dim).astype(np.float32)
    return v / (np.linalg.norm(v) + 1e-9)


def _encode_png(img: np.ndarray) -> bytes:
    import cv2

    _, buf = cv2.imencode(".png", img)
    return buf.tobytes()


def _encode_jpeg(img: np.ndarray) -> bytes:
    import cv2

    _, buf = cv2.imencode(".jpg", img)
    return buf.tobytes()


# ─────────────────────────────────────────────────────────────────────────────
#  DetectedFace dataclass
# ─────────────────────────────────────────────────────────────────────────────


class TestDetectedFace:
    def test_construction(self):
        emb = _normalized_vec(128)
        face = DetectedFace(embedding=emb, bbox=(10, 90, 80, 20), confidence=0.95)
        assert face.embedding is emb
        assert face.bbox == (10, 90, 80, 20)
        assert face.confidence == 0.95

    def test_embedding_stored_by_reference(self):
        emb = _normalized_vec(128)
        face = DetectedFace(embedding=emb, bbox=(0, 0, 0, 0), confidence=1.0)
        assert face.embedding is emb

    def test_accepts_zero_confidence(self):
        face = DetectedFace(
            embedding=np.zeros(128, dtype=np.float32), bbox=(0, 0, 0, 0), confidence=0.0
        )
        assert face.confidence == 0.0


# ─────────────────────────────────────────────────────────────────────────────
#  _is_bgr
# ─────────────────────────────────────────────────────────────────────────────


class TestIsBgr:
    def test_blue_heavy_image_is_bgr(self):
        # Channel 0 (Blue in BGR) >> Channel 2 (Red in BGR)
        img = _solid_image(50, 50, b=200, g=50, r=10)
        assert _is_bgr(img) is True

    def test_red_heavy_image_is_not_bgr(self):
        # Channel 2 (which would be Red in BGR) is highest
        img = _solid_image(50, 50, b=10, g=50, r=200)
        assert _is_bgr(img) is False

    def test_equal_channels_returns_false(self):
        img = _solid_image(50, 50, b=100, g=100, r=100)
        assert _is_bgr(img) is False

    def test_small_image(self):
        img = _solid_image(1, 1, b=255, g=0, r=0)
        assert _is_bgr(img) is True

    def test_large_image(self):
        img = _solid_image(2000, 2000, b=200, g=100, r=50)
        assert _is_bgr(img) is True

    def test_returns_bool(self):
        img = _random_image()
        result = _is_bgr(img)
        assert isinstance(result, bool)


# ─────────────────────────────────────────────────────────────────────────────
#  decode_image
# ─────────────────────────────────────────────────────────────────────────────


class TestDecodeImage:
    def test_decodes_valid_png(self):
        img = _random_image(64, 64)
        data = _encode_png(img)
        result = decode_image(data)
        assert result is not None
        assert result.shape == (64, 64, 3)
        assert result.dtype == np.uint8

    def test_decodes_valid_jpeg(self):
        img = _random_image(128, 128)
        data = _encode_jpeg(img)
        result = decode_image(data)
        assert result.shape == (128, 128, 3)

    def test_raises_on_empty_bytes(self):
        import cv2

        # OpenCV raises cv2.error on empty buffer before returning None
        with pytest.raises((ValueError, cv2.error)):
            decode_image(b"")

    def test_raises_on_random_garbage(self):
        with pytest.raises(ValueError, match="Could not decode"):
            decode_image(b"\x00\x01\x02\x03" * 50)

    def test_raises_on_truncated_jpeg(self):
        img = _random_image(64, 64)
        data = _encode_jpeg(img)
        with pytest.raises(ValueError):
            decode_image(data[:20])  # truncated header

    def test_output_is_numpy_array(self):
        img = _random_image(32, 32)
        result = decode_image(_encode_png(img))
        assert isinstance(result, np.ndarray)

    def test_output_has_correct_shape_non_square(self):
        img = np.random.randint(0, 256, (60, 120, 3), dtype=np.uint8)
        import cv2

        _, buf = cv2.imencode(".png", img)
        result = decode_image(buf.tobytes())
        assert result.shape == (60, 120, 3)


# ─────────────────────────────────────────────────────────────────────────────
#  resize_if_needed
# ─────────────────────────────────────────────────────────────────────────────


class TestResizeIfNeeded:
    def test_small_image_not_resized(self):
        img = _random_image(100, 100)
        result = resize_if_needed(img, max_px=1920)
        assert result.shape == (100, 100, 3)
        assert result is img  # same object, no copy

    def test_wide_image_resized_by_width(self):
        img = _random_image(100, 3000)
        result = resize_if_needed(img, max_px=1920)
        assert result.shape[1] == 1920
        assert result.shape[0] < 100

    def test_tall_image_resized_by_height(self):
        img = _random_image(3000, 100)
        result = resize_if_needed(img, max_px=1920)
        assert result.shape[0] == 1920
        assert result.shape[1] < 100

    def test_exact_max_not_resized(self):
        img = _random_image(1920, 1080)
        result = resize_if_needed(img, max_px=1920)
        assert result.shape == (1920, 1080, 3)

    def test_one_px_over_max_is_resized(self):
        img = _random_image(1921, 1080)
        result = resize_if_needed(img, max_px=1920)
        assert result.shape[0] <= 1920

    def test_aspect_ratio_preserved_wide(self):
        img = _random_image(100, 200)  # 2:1 ratio
        result = resize_if_needed(img, max_px=100)
        h, w = result.shape[:2]
        assert abs(w / h - 2.0) < 0.1

    def test_aspect_ratio_preserved_tall(self):
        img = _random_image(200, 100)  # 1:2 ratio
        result = resize_if_needed(img, max_px=100)
        h, w = result.shape[:2]
        assert abs(h / w - 2.0) < 0.1

    def test_output_is_numpy_uint8(self):
        img = _random_image(2000, 2000)
        result = resize_if_needed(img, max_px=640)
        assert result.dtype == np.uint8

    def test_custom_max_px(self):
        img = _random_image(500, 500)
        result = resize_if_needed(img, max_px=250)
        assert max(result.shape[:2]) == 250

    def test_square_image_stays_square(self):
        img = _random_image(4000, 4000)
        result = resize_if_needed(img, max_px=1920)
        h, w = result.shape[:2]
        assert h == w == 1920


# ─────────────────────────────────────────────────────────────────────────────
#  load_model factory
# ─────────────────────────────────────────────────────────────────────────────


class TestLoadModel:
    def test_unknown_name_raises_value_error(self):
        with pytest.raises(ValueError, match="Unknown face model"):
            load_model("banana")

    def test_empty_name_raises_value_error(self):
        with pytest.raises(ValueError):
            load_model("")

    def test_case_insensitive_face_recognition(self):
        with patch("shared.face_model.FaceRecognitionModel") as MockModel:
            MockModel.return_value = MagicMock()
            load_model("FACE_RECOGNITION")
            MockModel.assert_called_once()

    def test_insightface_raises_runtime_error_when_not_installed(self):
        with patch.dict("sys.modules", {"insightface": None, "insightface.app": None}):
            with pytest.raises((RuntimeError, ImportError, ModuleNotFoundError)):
                load_model("insightface")

    def test_face_recognition_reads_env_cnn(self, monkeypatch):
        monkeypatch.setenv("USE_CNN_DETECTION", "1")
        with patch("shared.face_model.FaceRecognitionModel") as MockModel:
            MockModel.return_value = MagicMock()
            load_model("face_recognition")
            call_kwargs = MockModel.call_args
            assert call_kwargs[1].get("use_cnn") is True or call_kwargs[0][0] is True

    def test_face_recognition_reads_env_jitters(self, monkeypatch):
        monkeypatch.setenv("NUM_JITTERS", "3")
        with patch("shared.face_model.FaceRecognitionModel") as MockModel:
            MockModel.return_value = MagicMock()
            load_model("face_recognition")
            call_args = MockModel.call_args
            # num_jitters=3 should be passed
            all_args = list(call_args[0]) + list(call_args[1].values())
            assert 3 in all_args


# ─────────────────────────────────────────────────────────────────────────────
#  FaceRecognitionModel  (mocked face_recognition library)
# ─────────────────────────────────────────────────────────────────────────────


class TestFaceRecognitionModel:
    """
    All tests mock the 'face_recognition' library so dlib is not required.
    """

    def _make_model(self, mock_fr=None) -> FaceRecognitionModel:
        fr = mock_fr or MagicMock()
        with patch(
            "builtins.__import__",
            side_effect=lambda name, *a, **kw: (
                fr if name == "face_recognition" else __import__(name, *a, **kw)
            ),
        ):
            model = FaceRecognitionModel.__new__(FaceRecognitionModel)
            model._fr = fr
            model._detection_model = "hog"
            model._num_jitters = 1
        return model

    # ── embedding_dim ─────────────────────────────────────────────────────────

    def test_embedding_dim_is_128(self):
        model = self._make_model()
        assert model.embedding_dim == 128

    # ── compare ───────────────────────────────────────────────────────────────

    def test_compare_identical_embeddings_is_one(self):
        model = self._make_model()
        v = _normalized_vec(128, seed=7)
        score = model.compare(v, v)
        assert abs(score - 1.0) < 1e-5

    def test_compare_orthogonal_embeddings_is_zero(self):
        model = self._make_model()
        v1 = np.zeros(128, dtype=np.float32)
        v1[0] = 1.0
        v2 = np.zeros(128, dtype=np.float32)
        v2[1] = 1.0
        score = model.compare(v1, v2)
        assert abs(score) < 1e-6

    def test_compare_is_symmetric(self):
        model = self._make_model()
        a = _normalized_vec(128, seed=1)
        b = _normalized_vec(128, seed=2)
        assert abs(model.compare(a, b) - model.compare(b, a)) < 1e-6

    def test_compare_returns_float(self):
        model = self._make_model()
        v = _normalized_vec(128)
        assert isinstance(model.compare(v, v), float)

    def test_compare_opposite_vectors_is_minus_one(self):
        model = self._make_model()
        v = _normalized_vec(128, seed=3)
        score = model.compare(v, -v)
        assert abs(score - (-1.0)) < 1e-5

    # ── get_embeddings ────────────────────────────────────────────────────────

    def test_get_embeddings_returns_empty_when_no_faces(self):
        fr = MagicMock()
        fr.face_locations.return_value = []
        model = self._make_model(fr)
        img = _random_image()
        result = model.get_embeddings(img)
        assert result == []

    def test_get_embeddings_returns_one_face(self):
        fr = MagicMock()
        enc = np.random.randn(128).astype(np.float32)
        enc /= np.linalg.norm(enc)
        fr.face_locations.return_value = [(10, 90, 80, 20)]
        fr.face_encodings.return_value = [enc]
        model = self._make_model(fr)
        results = model.get_embeddings(_random_image())
        assert len(results) == 1
        assert isinstance(results[0], DetectedFace)
        assert results[0].bbox == (10, 90, 80, 20)
        assert results[0].confidence == 1.0

    def test_get_embeddings_normalizes_output(self):
        fr = MagicMock()
        raw_enc = np.random.randn(128).astype(np.float32) * 100  # large magnitude
        fr.face_locations.return_value = [(0, 50, 50, 0)]
        fr.face_encodings.return_value = [raw_enc]
        model = self._make_model(fr)
        results = model.get_embeddings(_random_image())
        norm = np.linalg.norm(results[0].embedding)
        assert abs(norm - 1.0) < 1e-5

    def test_get_embeddings_output_is_float32(self):
        fr = MagicMock()
        enc = np.random.randn(128).astype(np.float64)  # float64 input
        enc /= np.linalg.norm(enc)
        fr.face_locations.return_value = [(0, 50, 50, 0)]
        fr.face_encodings.return_value = [enc]
        model = self._make_model(fr)
        results = model.get_embeddings(_random_image())
        assert results[0].embedding.dtype == np.float32

    def test_get_embeddings_multiple_faces(self):
        fr = MagicMock()
        enc1 = _normalized_vec(128, seed=1)
        enc2 = _normalized_vec(128, seed=2)
        fr.face_locations.return_value = [(10, 90, 80, 20), (100, 190, 180, 120)]
        fr.face_encodings.return_value = [enc1, enc2]
        model = self._make_model(fr)
        results = model.get_embeddings(_random_image(300, 300))
        assert len(results) == 2

    def test_get_embeddings_converts_bgr_to_rgb(self):
        """BGR image should be flipped to RGB before calling face_recognition."""
        fr = MagicMock()
        fr.face_locations.return_value = []
        model = self._make_model(fr)
        # blue-heavy image → _is_bgr returns True → should flip channels
        bgr_img = _solid_image(50, 50, b=200, g=50, r=10)
        model.get_embeddings(bgr_img)
        # Check that face_locations was called with the flipped (RGB) image
        call_args = fr.face_locations.call_args[0][0]
        # After flip: channel[0] should now be r=10, not b=200
        assert int(call_args[:, :, 0].mean()) < 50

    def test_get_embeddings_passes_detection_model(self):
        fr = MagicMock()
        fr.face_locations.return_value = []
        model = self._make_model(fr)
        model._detection_model = "cnn"
        model.get_embeddings(_random_image())
        _, kwargs = fr.face_locations.call_args
        assert kwargs.get("model") == "cnn"


# ─────────────────────────────────────────────────────────────────────────────
#  InsightFaceModel  (import-error path only — no onnx needed)
# ─────────────────────────────────────────────────────────────────────────────


class TestInsightFaceModel:
    def test_raises_runtime_error_when_package_missing(self):

        with patch.dict(
            "sys.modules",
            {
                "insightface": None,
                "insightface.app": None,
            },
        ):
            with pytest.raises((RuntimeError, ImportError, ModuleNotFoundError, TypeError)):
                InsightFaceModel()

    def test_embedding_dim_is_512_when_instantiated(self):
        """Test embedding_dim without actually instantiating InsightFace."""
        mock_app = MagicMock()
        with patch("shared.face_model.InsightFaceModel.__init__", return_value=None):
            model = InsightFaceModel.__new__(InsightFaceModel)
            model._app = mock_app
        assert model.embedding_dim == 512

    def test_compare_uses_dot_product(self):
        """InsightFace compare should behave identically to FaceRecognitionModel.compare."""
        with patch("shared.face_model.InsightFaceModel.__init__", return_value=None):
            model = InsightFaceModel.__new__(InsightFaceModel)
        a = _normalized_vec(512, seed=10)
        b = _normalized_vec(512, seed=11)
        score = model.compare(a, b)
        expected = float(np.dot(a, b))
        assert abs(score - expected) < 1e-6
