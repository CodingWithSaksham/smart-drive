import pytest
import numpy as np
import math
import sys
from unittest.mock import MagicMock, patch

# Create a dummy module so we can test without it
dummy_fr = MagicMock()
sys.modules['face_recognition'] = dummy_fr

from inference import InferenceEngine

@pytest.fixture
def engine():
    e = InferenceEngine(expected_dim=128)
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

@patch("inference.face_recognition")
@patch("inference.cv2.imdecode")
@patch("inference.cv2.cvtColor")
@pytest.mark.asyncio
async def test_extract_faces_valid(mock_cvt, mock_imdecode, mock_fr, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    mock_cvt.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_fr.face_locations.return_value = [(0, 10, 10, 0)]
    raw_emb = np.ones(128, dtype=np.float32)
    mock_fr.face_encodings.return_value = [raw_emb]
    
    res = await engine.extract_faces(b"image_bytes")
    assert len(res) == 1
    assert len(res[0]) == 128

@patch("inference.face_recognition")
@patch("inference.cv2.imdecode")
@patch("inference.cv2.cvtColor")
@pytest.mark.asyncio
async def test_extract_faces_invalid_shape(mock_cvt, mock_imdecode, mock_fr, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    mock_cvt.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_fr.face_locations.return_value = [(0, 10, 10, 0)]
    mock_fr.face_encodings.return_value = [np.ones(512, dtype=np.float32)]
    
    with pytest.raises(ValueError, match="Unexpected embedding shape"):
        await engine.extract_faces(b"image_bytes")

@patch("inference.face_recognition")
@patch("inference.cv2.imdecode")
@patch("inference.cv2.cvtColor")
@pytest.mark.asyncio
async def test_extract_faces_non_finite(mock_cvt, mock_imdecode, mock_fr, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    mock_cvt.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_fr.face_locations.return_value = [(0, 10, 10, 0)]
    raw_emb = np.ones(128, dtype=np.float32)
    raw_emb[0] = np.nan
    mock_fr.face_encodings.return_value = [raw_emb]
    
    with pytest.raises(ValueError, match="non-finite values"):
        await engine.extract_faces(b"image_bytes")

@patch("inference.face_recognition")
@patch("inference.cv2.imdecode")
@patch("inference.cv2.cvtColor")
@pytest.mark.asyncio
async def test_extract_faces_inference_error(mock_cvt, mock_imdecode, mock_fr, engine):
    mock_imdecode.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    mock_cvt.return_value = np.zeros((100, 100, 3), dtype=np.uint8)
    
    mock_fr.face_locations.side_effect = Exception("Model crashed")
    
    with pytest.raises(RuntimeError, match="Inference error"):
        await engine.extract_faces(b"image_bytes")

def test_initialize_missing_package():
    with patch("inference.face_recognition", None):
        e = InferenceEngine()
        with pytest.raises(RuntimeError, match="face_recognition package is not installed"):
            e.initialize()
