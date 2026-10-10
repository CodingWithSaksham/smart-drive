import asyncio
import os
import time
import pytest
from inference import InferenceEngine
import cv2
import numpy as np

# This is a manual smoke test to validate real model behavior.
# It should only be run when weights are explicitly authorized and downloaded (Dlib includes them by default via face_recognition).

TEST_IMAGE_PATH = os.environ.get("TEST_FACE_IMAGE", "tests/data/sample_face.jpg")

@pytest.mark.asyncio
async def test_real_model_smoke():
    engine = InferenceEngine(expected_dim=128)
    
    # 1. Initialization
    t0 = time.time()
    engine.initialize()
    t1 = time.time()
    init_latency = t1 - t0
    print(f"Model initialization latency: {init_latency:.3f}s")
    
    # Check that calling initialize again is instantaneous
    engine.initialize()
    
    # Negative tests
    # Empty image
    res = await engine.extract_faces(b"")
    assert res == [], "Empty bytes should return no faces"
    
    # Invalid image
    res = await engine.extract_faces(b"invalid_bytes")
    assert res == [], "Invalid bytes should return no faces"
    
    # Generate a pure black image (no face)
    black_img = np.zeros((400, 400, 3), dtype=np.uint8)
    _, buffer = cv2.imencode('.jpg', black_img)
    black_bytes = buffer.tobytes()
    
    t0 = time.time()
    res = await engine.extract_faces(black_bytes)
    t1 = time.time()
    print(f"No-face inference latency: {t1 - t0:.3f}s")
    assert res == [], "Black image should return no faces"
    
    if not os.path.exists(TEST_IMAGE_PATH):
        pytest.fail(f"TEST SETUP FAILURE: Authorized test image not found at {TEST_IMAGE_PATH}. Cannot verify real inference.")
        
    # Read the valid test image
    with open(TEST_IMAGE_PATH, "rb") as f:
        image_bytes = f.read()
        
    t0 = time.time()
    res = await engine.extract_faces(image_bytes)
    t1 = time.time()
    print(f"Valid face inference latency: {t1 - t0:.3f}s")
    
    assert len(res) >= 1, "At least one face should be detected"
    assert len(res[0]) == 128, "Embedding shape must be exactly 128"
    assert np.isfinite(res[0]).all(), "Embedding must contain finite values"
    assert isinstance(res[0][0], float), "Embedding values must be floats"
