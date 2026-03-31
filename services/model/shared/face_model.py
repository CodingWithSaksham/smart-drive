"""
shared/face_model.py

Unified face model abstraction.
Supports:
  - face_recognition  (dlib HOG/CNN, 128-d embeddings)
  - insightface       (ArcFace, 512-d embeddings — plug in for higher accuracy)

The model is loaded ONCE per process (not per request).
Worker processes each load their own copy to avoid shared-state issues with dlib.
"""

from __future__ import annotations

from abc import ABC, abstractmethod
from dataclasses import dataclass
import logging
import os

import numpy as np

logger = logging.getLogger(__name__)


@dataclass
class DetectedFace:
    embedding: np.ndarray  # float32, L2-normalized
    bbox: tuple[int, int, int, int]  # top, right, bottom, left
    confidence: float  # detection confidence (0-1)


class BaseFaceModel(ABC):
    @abstractmethod
    def get_embeddings(self, image: np.ndarray) -> list[DetectedFace]:
        """Extract face embeddings from a BGR/RGB numpy image."""
        ...

    @abstractmethod
    def compare(self, emb_a: np.ndarray, emb_b: np.ndarray) -> float:
        """Return cosine similarity between two embeddings (0-1)."""
        ...

    @property
    @abstractmethod
    def embedding_dim(self) -> int: ...


# ──────────────────────────────────────────────────────────────────────────────
#  face_recognition backend (default)
# ──────────────────────────────────────────────────────────────────────────────


class FaceRecognitionModel(BaseFaceModel):
    """
    Wraps the `face_recognition` library (dlib under the hood).
    Uses the CNN model for detection when available (more accurate, GPU optional).
    """

    def __init__(self, use_cnn: bool = False, num_jitters: int = 1) -> None:
        import face_recognition as fr  # lazy import — only in worker processes

        self._fr = fr
        self._detection_model = "cnn" if use_cnn else "hog"
        self._num_jitters = num_jitters
        logger.info(
            "FaceRecognitionModel ready | detection=%s jitters=%d",
            self._detection_model,
            num_jitters,
        )

    def get_embeddings(self, image: np.ndarray) -> list[DetectedFace]:
        # face_recognition expects RGB
        if image.ndim == 3 and image.shape[2] == 3:
            rgb = image[:, :, ::-1].copy() if _is_bgr(image) else image
        else:
            rgb = image

        locations = self._fr.face_locations(rgb, model=self._detection_model)
        if not locations:
            return []

        raw_encodings = self._fr.face_encodings(
            rgb, known_face_locations=locations, num_jitters=self._num_jitters
        )

        results: list[DetectedFace] = []
        for enc, loc in zip(raw_encodings, locations):
            top, right, bottom, left = loc
            norm = enc / (np.linalg.norm(enc) + 1e-9)
            results.append(
                DetectedFace(
                    embedding=norm.astype(np.float32),
                    bbox=(top, right, bottom, left),
                    confidence=1.0,  # face_recognition doesn't expose raw score
                )
            )
        return results

    def compare(self, emb_a: np.ndarray, emb_b: np.ndarray) -> float:
        return float(np.dot(emb_a, emb_b))  # dot of normalized = cosine sim

    @property
    def embedding_dim(self) -> int:
        return 128


class InsightFaceModel(BaseFaceModel):
    """
    ArcFace (R100) via insightface.
    512-d embeddings, significantly more accurate at scale.
    Requires: pip install insightface onnxruntime-gpu
    """

    def __init__(self, providers: list[str] | None = None) -> None:
        from insightface.app import FaceAnalysis

        self._app = FaceAnalysis(
            name="buffalo_l",
            providers=providers or ["CUDAExecutionProvider", "CPUExecutionProvider"],
        )
        self._app.prepare(ctx_id=0, det_size=(640, 640))
        logger.info("InsightFaceModel (ArcFace R100) ready")

    def get_embeddings(self, image: np.ndarray) -> list[DetectedFace]:
        # InsightFace expects BGR
        faces = self._app.get(image)
        results: list[DetectedFace] = []
        for face in faces:
            emb = face.embedding.astype(np.float32)
            emb /= np.linalg.norm(emb) + 1e-9
            bbox = face.bbox.astype(int)
            results.append(
                DetectedFace(
                    embedding=emb,
                    bbox=(bbox[1], bbox[2], bbox[3], bbox[0]),  # adapt to top,r,b,l
                    confidence=float(face.det_score),
                )
            )
        return results

    def compare(self, emb_a: np.ndarray, emb_b: np.ndarray) -> float:
        return float(np.dot(emb_a, emb_b))

    @property
    def embedding_dim(self) -> int:
        return 512


def load_model(name: str = "face_recognition") -> BaseFaceModel:
    """
    Process-local model loader.
    Call once at worker startup — NOT in the main process.
    """
    name = name.lower()
    if name == "face_recognition":
        use_cnn = os.getenv("USE_CNN_DETECTION", "0") == "1"
        jitters = int(os.getenv("NUM_JITTERS", "1"))
        return FaceRecognitionModel(use_cnn=use_cnn, num_jitters=jitters)
    elif name == "insightface":
        return InsightFaceModel()
    else:
        raise ValueError(f"Unknown face model: {name!r}. Use 'face_recognition' or 'insightface'.")


# ──────────────────────────────────────────────────────────────────────────────
#  Helpers
# ──────────────────────────────────────────────────────────────────────────────


def _is_bgr(img: np.ndarray) -> bool:
    """Heuristic: if blue channel mean > red channel mean, likely BGR."""
    return float(img[:, :, 0].mean()) > float(img[:, :, 2].mean())


def decode_image(data: bytes) -> np.ndarray:
    """Decode raw image bytes → numpy uint8 RGB array."""
    import cv2

    buf = np.frombuffer(data, dtype=np.uint8)
    img = cv2.imdecode(buf, cv2.IMREAD_COLOR)
    if img is None:
        raise ValueError("Could not decode image bytes")
    return img  # BGR; callers convert as needed


def resize_if_needed(img: np.ndarray, max_px: int = 1920) -> np.ndarray:
    """Downscale oversized images to speed up detection without loss of faces."""
    import cv2

    h, w = img.shape[:2]
    if max(h, w) <= max_px:
        return img
    scale = max_px / max(h, w)
    new_w, new_h = int(w * scale), int(h * scale)
    return cv2.resize(img, (new_w, new_h), interpolation=cv2.INTER_AREA)
