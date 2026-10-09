import pytest
import numpy as np
import math
from unittest.mock import MagicMock, patch
from inference import InferenceEngine

@pytest.fixture
def engine():
    e = InferenceEngine(expected_dim=512)
    # forcefully mark as initialized for most tests that don't test initialization
    e._initialized = True
    return e

@pytest.mark.asyncio
async def test_extract_faces_uninitialized():
    e = InferenceEngine()
    with pytest.raises(RuntimeError, match="not initialized"):
        await e.extract_faces(b"test")

@pytest.mark.asyncio
async def test_extract_faces_empty_bytes(engine):
    assert await engine.extract_faces(b"") == []

@patch("inference.cv2.imdecode")
@pytest.mark.asyncio
async def test_extract_faces_invalid_image(mock_imdecode, engine):
    mock_imdecode.return_value = None
    assert await engine.extract_faces(b"invalid_bytes") == []

@patch("inference.cv2.imdecode")
@pytest.mark.asyncio
async def test_extract_faces_exception_on_decode(mock_imdecode, engine):
    mock_imdecode.side_effect = Exception("OpenCV Error")
    assert await engine.extract_faces(b"some_bytes") == []

@patch("inference.cv2.imdecode")
@pytest.mark.asyncio
async def test_extract_faces_valid(mock_imdecode, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_app = MagicMock()
    mock_face = MagicMock()
    # Create a dummy embedding
    raw_emb = np.ones(512, dtype=np.float32)
    mock_face.embedding = raw_emb
    mock_app.get.return_value = [mock_face]
    
    engine.app = mock_app
    
    res = await engine.extract_faces(b"image_bytes")
    assert len(res) == 1
    assert len(res[0]) == 512
    # Ensure it's normalized
    assert math.isclose(np.linalg.norm(res[0]), 1.0, rel_tol=1e-5)

@patch("inference.cv2.imdecode")
@pytest.mark.asyncio
async def test_extract_faces_invalid_shape(mock_imdecode, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_app = MagicMock()
    mock_face = MagicMock()
    # Wrong shape
    mock_face.embedding = np.ones(128, dtype=np.float32)
    mock_app.get.return_value = [mock_face]
    engine.app = mock_app
    
    with pytest.raises(ValueError, match="Unexpected embedding shape"):
        await engine.extract_faces(b"image_bytes")

@patch("inference.cv2.imdecode")
@pytest.mark.asyncio
async def test_extract_faces_non_finite(mock_imdecode, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_app = MagicMock()
    mock_face = MagicMock()
    raw_emb = np.ones(512, dtype=np.float32)
    raw_emb[0] = np.nan
    mock_face.embedding = raw_emb
    mock_app.get.return_value = [mock_face]
    engine.app = mock_app
    
    with pytest.raises(ValueError, match="non-finite values"):
        await engine.extract_faces(b"image_bytes")

@patch("inference.cv2.imdecode")
@pytest.mark.asyncio
async def test_extract_faces_inference_error(mock_imdecode, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_app = MagicMock()
    mock_app.get.side_effect = Exception("Model crashed")
    engine.app = mock_app
    
    with pytest.raises(RuntimeError, match="Inference error"):
        await engine.extract_faces(b"image_bytes")

# Smoke test for initialization if insightface is available
def test_initialize_missing_package():
    with patch("inference.FaceAnalysis", None):
        e = InferenceEngine()
        with pytest.raises(RuntimeError, match="insightface package is not installed"):
            e.initialize()
