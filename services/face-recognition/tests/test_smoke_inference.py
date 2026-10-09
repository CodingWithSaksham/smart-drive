import asyncio
import os
import time
import pytest
from inference import InferenceEngine

# This is a manual smoke test to validate real model behavior.
# It should only be run when weights are explicitly authorized and downloaded.

@pytest.mark.skipif(
    not os.path.exists("E:/insightface_models/models/buffalo_l"),
    reason="Authorized model weights are not present. Skipping real inference smoke test."
)
@pytest.mark.asyncio
async def test_real_model_smoke():
    engine = InferenceEngine(expected_dim=512)
    
    # 1. Initialization
    t0 = time.time()
    engine.initialize()
    t1 = time.time()
    init_latency = t1 - t0
    print(f"Model initialization latency: {init_latency:.3f}s")
    
    # Check that calling initialize again is instantaneous
    engine.initialize()
    
    # Create dummy images for testing (since we don't have a real test image)
    import cv2
    import numpy as np
    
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
    
    # Since we can't reliably generate a face image programmatically that InsightFace detects, 
    # and we do not have a real authorized image, we stop here. 
    # If a valid image is provided, we would load it and assert:
    # assert len(res) == expected_faces
    # assert len(res[0]) == 512
    # assert np.isfinite(res[0]).all()
    # assert math.isclose(np.linalg.norm(res[0]), 1.0, rel_tol=1e-5)
