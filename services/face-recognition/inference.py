import logging
import math
import numpy as np
import cv2

# We import insightface dynamically so we can handle missing dependencies gracefully
try:
    from insightface.app import FaceAnalysis
except ImportError:
    FaceAnalysis = None

logger = logging.getLogger(__name__)

class InferenceEngine:
    def __init__(self, expected_dim: int = 512):
        self.expected_dim = expected_dim
        self.app = None
        self._initialized = False

    def initialize(self):
        """Initializes the model weights and runtime. Should be called once on startup."""
        if self._initialized:
            return

        if FaceAnalysis is None:
            raise RuntimeError(
                "insightface package is not installed. Cannot initialize inference engine."
            )

        try:
            import os
            model_dir = "E:/insightface_models/models/buffalo_l"
            if not os.path.exists(model_dir):
                raise RuntimeError(f"Required model weights not found at {model_dir}. Download is disabled for compliance.")

            # We use 'buffalo_l' which provides 512d embeddings. 
            # Note: The model weights for 'buffalo_l' (ArcFace) are strictly for non-commercial research purposes.
            # See InsightFace license (MIT for code, but weights have strict commercial restrictions).
            self.app = FaceAnalysis(name="buffalo_l", root="E:/insightface_models")
            
            # Prepare with CPU or GPU. We default to CPU (ctx_id=-1) for broad compatibility.
            # Det_size restricts the maximum image dimension to process.
            self.app.prepare(ctx_id=-1, det_size=(640, 640))
            self._initialized = True
            logger.info("InsightFace model initialized successfully.")
        except Exception as e:
            logger.error(f"Failed to initialize InsightFace model: {e}")
            raise RuntimeError(f"Failed to initialize InsightFace model: {e}")

    async def extract_faces(self, image_bytes: bytes) -> list[list[float]]:
        """
        Takes raw image bytes, decodes them, detects faces, aligns them, 
        and returns a list of normalized embeddings.
        """
        if not self._initialized:
            raise RuntimeError("InferenceEngine is not initialized.")

        if not image_bytes:
            return []

        # Decode image safely
        try:
            np_arr = np.frombuffer(image_bytes, np.uint8)
            img = cv2.imdecode(np_arr, cv2.IMREAD_COLOR)
            if img is None:
                logger.warning("Failed to decode image bytes.")
                return []
        except Exception as e:
            logger.warning(f"Error decoding image: {e}")
            return []

        # Get faces
        try:
            faces = self.app.get(img)
        except Exception as e:
            logger.error(f"Inference error during get(): {e}")
            raise RuntimeError(f"Inference error: {e}")

        embeddings = []
        for face in faces:
            emb = face.embedding
            if emb is None:
                continue
            
            # Validate shape
            if emb.shape != (self.expected_dim,):
                logger.error(f"Unexpected embedding shape: {emb.shape}")
                raise ValueError(f"Unexpected embedding shape: {emb.shape}")
            
            # Validate dtype and finiteness
            if not np.isfinite(emb).all():
                logger.error("Embedding contains non-finite values.")
                raise ValueError("Embedding contains non-finite values.")

            # Normalize (L2 norm)
            norm = np.linalg.norm(emb)
            if norm == 0:
                logger.error("Embedding has zero norm.")
                raise ValueError("Embedding has zero norm.")
            
            emb_normalized = emb / norm
            
            # Convert to float list
            embeddings.append(emb_normalized.tolist())

        return embeddings
