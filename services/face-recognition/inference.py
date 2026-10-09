import logging
import numpy as np
import cv2

try:
    import face_recognition
except ImportError:
    face_recognition = None

logger = logging.getLogger(__name__)

class InferenceEngine:
    def __init__(self, expected_dim: int = 128):
        self.expected_dim = expected_dim
        self._initialized = False

    def initialize(self):
        """Initializes the model weights and runtime. Should be called once on startup."""
        if self._initialized:
            return

        if face_recognition is None:
            raise RuntimeError(
                "face_recognition package is not installed. Cannot initialize inference engine."
            )
            
        self._initialized = True
        logger.info("face_recognition (dlib) initialized successfully.")

    async def extract_faces(self, image_bytes: bytes) -> list[list[float]]:
        """
        Takes raw image bytes, decodes them, detects faces, aligns them, 
        and returns a list of 128d embeddings using the dlib model.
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
                
            # Convert BGR (OpenCV) to RGB (face_recognition)
            img = cv2.cvtColor(img, cv2.COLOR_BGR2RGB)
        except Exception as e:
            logger.warning(f"Error decoding image: {e}")
            return []

        # Get faces
        try:
            # We use model="small" which uses the 5-point landmark model
            # as requested to avoid the 68-point model's commercial restrictions.
            # However, the `face_encodings` method in face_recognition hardcodes the use of 68-point 
            # if model="large" (default). We pass model="small".
            face_locations = face_recognition.face_locations(img)
            
            if not face_locations:
                return []
                
            encodings = face_recognition.face_encodings(img, known_face_locations=face_locations, model="small")
        except Exception as e:
            logger.error(f"Inference error during face_encodings(): {e}")
            raise RuntimeError(f"Inference error: {e}")

        embeddings = []
        for emb in encodings:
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

            # Note: We do NOT normalize the dlib 128d vectors as requested:
            # "Preserve the model's raw embedding behavior unless normalization is explicitly chosen"
            # dlib vectors are compared via L2 distance directly.
            
            # Convert to float list
            embeddings.append(emb.tolist())

        return embeddings
