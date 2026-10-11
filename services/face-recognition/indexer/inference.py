"""The inference boundary: find faces and embed them with dlib.

``face_recognition`` (dlib's HOG detector plus its 128-D ResNet encoder) is the
only engine behind this boundary. It is imported inside
:meth:`InferenceEngine.initialize`, so importing this module or constructing an
engine loads no weights and starts nothing: the application lifespan builds one
engine per process and hands it out through a provider.

Two rules hold all the way through:

* Every failure raises :class:`InferenceError` — a model that will not load, a
  library that raises, a vector of the wrong size, or one holding NaN. Nothing is
  logged and skipped: a dropped vector reads downstream as "this face matched
  nobody", which is the one outcome that must not happen by accident.
* No image, crop or embedding is logged, put in an error message, or kept on the
  instance.
"""

from __future__ import annotations

import logging
from dataclasses import dataclass
from typing import Any, Literal, Protocol, TypeAlias, runtime_checkable

import numpy as np

logger = logging.getLogger(__name__)

EMBEDDING_DIM = 128
BBox: TypeAlias = tuple[int, int, int, int]  # dlib's order: top, right, bottom, left

# face_recognition's 5-point landmark model, named rather than left to the
# default: alignment is part of what a stored vector means, so changing it is a
# re-index under a new `face_preprocessing_version`, not a detail.
_ENCODING_MODEL = "small"


class InferenceError(RuntimeError):
    """The one failure type this boundary raises.

    A ``RuntimeError`` because none of these are programming errors: the model
    did not load, the library raised, or a vector came back that cannot be
    trusted in the index.
    """


@dataclass(frozen=True)
class DetectedFace:
    """One face found in one photo.

    ``index`` is the face's ordinal within its photo — the value the stored
    ``face_index`` and the result contract refer to — so for a given photo and
    detection order it must not move.
    """

    index: int
    bbox: BBox
    embedding: np.ndarray  # float32, L2-normalised
    confidence: float  # 1.0: dlib's HOG detector exposes no score


@runtime_checkable
class FaceEngine(Protocol):
    """What the signup path, the pipeline and the readiness check may assume.

    Instances are injected — built in the lifespan, reached through a provider —
    and tests substitute a stand-in that satisfies this protocol.
    """

    @property
    def is_initialized(self) -> bool:
        """Whether the model is loaded. Never runs inference, so a readiness check
        can read it on every probe."""
        ...

    def initialize(self) -> None:
        """Load and warm the model. Idempotent; raises ``InferenceError`` if it cannot load."""
        ...

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        """One ``DetectedFace`` per face, in the detector's order; ``[]`` if there are none."""
        ...

    def embed(self, image: np.ndarray, bbox: BBox) -> np.ndarray:
        """The L2-normalised embedding of the face at ``bbox``."""
        ...


class InferenceEngine:
    """dlib's ``face_recognition`` behind :class:`FaceEngine`.

    One instance per process, built by the lifespan; constructing it loads
    nothing.
    """

    def __init__(
        self,
        *,
        detection_model: Literal["hog", "cnn"] = "hog",
        num_jitters: int = 1,
        embedding_dim: int = EMBEDDING_DIM,
    ) -> None:
        self._detection_model = detection_model
        self._num_jitters = num_jitters
        self._embedding_dim = embedding_dim
        # The library, kept only once a model has actually loaded.
        self._face_recognition: Any = None
        self._initialized = False

    @property
    def is_initialized(self) -> bool:
        return self._initialized

    def initialize(self) -> None:
        """Import the library and run one detection, so a broken model fails here.

        Importing ``face_recognition`` loads dlib's detector and ResNet weights;
        the probe that follows proves they can actually execute, which is what
        the readiness endpoint promises once this returns.
        """
        if self._initialized:
            return

        try:
            import face_recognition

            face_recognition.face_locations(
                np.zeros((1, 1, 3), dtype=np.uint8), model=self._detection_model
            )
        except Exception as exc:
            raise InferenceError(f"the dlib face model could not be loaded: {exc}") from exc

        self._face_recognition = face_recognition
        self._initialized = True
        logger.info("dlib face engine ready (detection=%s)", self._detection_model)

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        """Detect every face in a decoded image and embed each one.

        ``image`` is an ``HxWx3`` array, BGR as OpenCV decodes it (RGB is
        tolerated by the channel check in :func:`_as_rgb`). Faces keep the order
        the detector returned them in, and each is embedded independently, so one
        face's failure never leaves another face's vector behind.
        """
        face_recognition = self._require_initialized()
        rgb = _as_rgb(image)

        try:
            locations = face_recognition.face_locations(rgb, model=self._detection_model)
        except Exception as exc:
            raise InferenceError(f"face detection failed: {exc}") from exc

        if not locations:
            return []

        try:
            encodings = face_recognition.face_encodings(
                rgb,
                known_face_locations=locations,
                num_jitters=self._num_jitters,
                model=_ENCODING_MODEL,
            )
        except Exception as exc:
            raise InferenceError(f"face encoding failed: {exc}") from exc

        # One vector per box, or the vectors cannot be matched back to faces.
        if len(encodings) != len(locations):
            raise InferenceError(
                f"the detector found {len(locations)} faces but the encoder produced "
                f"{len(encodings)} embeddings"
            )

        faces: list[DetectedFace] = []
        for index, (location, encoding) in enumerate(zip(locations, encodings, strict=True)):
            top, right, bottom, left = location
            faces.append(
                DetectedFace(
                    index=index,
                    bbox=(int(top), int(right), int(bottom), int(left)),
                    embedding=_checked_vector(encoding, self._embedding_dim),
                    confidence=1.0,  # dlib's HOG detector exposes no score
                )
            )
        return faces

    def embed(self, image: np.ndarray, bbox: BBox) -> np.ndarray:
        """Embed the single face inside a known box.

        The signup path knows where its face is, so nothing is searched for here.
        """
        face_recognition = self._require_initialized()
        rgb = _as_rgb(image)

        try:
            encodings = face_recognition.face_encodings(
                rgb,
                known_face_locations=[bbox],
                num_jitters=self._num_jitters,
                model=_ENCODING_MODEL,
            )
        except Exception as exc:
            raise InferenceError(f"face encoding failed: {exc}") from exc

        if len(encodings) != 1:
            raise InferenceError(f"expected one embedding for one box, got {len(encodings)}")

        return _checked_vector(encodings[0], self._embedding_dim)

    def _require_initialized(self) -> Any:
        """The library handle, or the failure that says why there is none."""
        if not self._initialized:
            raise InferenceError("the face engine is not initialized — call initialize() first")
        return self._face_recognition


def _as_rgb(image: np.ndarray) -> np.ndarray:
    """The array the model wants: RGB, ``HxWx3``.

    OpenCV decodes to BGR and the pretrained model was trained on RGB, so the
    channel order is guessed from the channel means — the heuristic this service
    has always used. An RGB image whose blue channel dominates would be misread;
    that is the cost of guessing here instead of tagging the array where it is
    decoded.
    """
    if image.ndim != 3 or image.shape[2] != 3:
        raise InferenceError(f"expected an HxWx3 image, got shape {image.shape}")
    if float(image[:, :, 0].mean()) > float(image[:, :, 2].mean()):
        return image[:, :, ::-1].copy()
    return image


def _checked_vector(embedding: Any, dim: int) -> np.ndarray:
    """The library's vector, validated, L2-normalised and cast to float32.

    A wrong-sized or non-finite vector is a failure of the job, never something
    to log and drop: silently skipping it would leave a face in the photo that
    the index never heard about.
    """
    try:
        vector = np.asarray(embedding, dtype=np.float64)
    except (TypeError, ValueError) as exc:
        raise InferenceError(
            f"the model returned no numeric vector: {type(embedding).__name__}"
        ) from exc

    if vector.shape != (dim,):
        raise InferenceError(f"expected a {dim}-D embedding, got shape {vector.shape}")

    if not np.isfinite(vector).all():
        raise InferenceError("the model returned a non-finite embedding")

    return (vector / (np.linalg.norm(vector) + 1e-9)).astype(np.float32)
