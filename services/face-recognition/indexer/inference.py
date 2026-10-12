"""The inference boundary: find faces and embed them with dlib.

``face_recognition`` (dlib's HOG detector plus its 128-D ResNet encoder) is the
only engine behind this boundary. It is imported inside
:meth:`InferenceEngine.initialize`, so importing this module or constructing an
engine loads no weights and starts nothing: the application lifespan builds one
engine per process and hands it out through a provider.

Three rules hold all the way through:

* Every failure raises :class:`InferenceError` — a model that will not load, a
  library that raises, a vector of the wrong size, or one holding NaN. Nothing is
  logged and skipped: a dropped vector reads downstream as "this face matched
  nobody", which is the one outcome that must not happen by accident.
* No image, crop or embedding is logged, put in an error message, or kept on the
  instance.
* Images arrive decoded, as ``HxWx3`` **RGB**. The engine does not guess a
  channel order: a blue-dominant RGB photo and a BGR one are indistinguishable
  by inspection, and guessing wrongly changes both the detection and the
  embedding without saying so. Converting is the decode site's job.
"""

from __future__ import annotations

import logging
from dataclasses import dataclass, field
from typing import Any, Literal, TypeAlias

import numpy as np

logger = logging.getLogger(__name__)

EMBEDDING_DIM = 128
BBox: TypeAlias = tuple[int, int, int, int]  # dlib's order: top, right, bottom, left

# face_recognition's 5-point landmark model, named rather than left to the
# default: alignment is part of what a stored vector means, so changing it is a
# re-index under a new `face_preprocessing_version`, not a detail.
_ENCODING_MODEL = "small"

# The image the startup probe is run through the configured detector: blank,
# square, and small enough to cost nothing. Its size is not free to choose.
# dlib's CNN refuses an image below its filter geometry — the 1x1 that used to
# be here raises "Filter windows must be small enough to fit into the padded
# image", and the smallest square it accepts is 4x4 — while HOG answers [] at
# any size at all. 8 is one doubling above that measured floor: still ~2 ms, and
# far enough that a dlib whose geometry shifts by a pixel cannot put startup
# back where FACE_DETECTION_MODEL=cnn left it.
_PROBE_IMAGE_PX = 8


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
    # Excluded from equality: the generated __eq__ would compare the array with
    # `==`, whose result is not a bool, so `face_a == face_b` would raise.
    embedding: np.ndarray = field(compare=False)  # float32, L2-normalised


class InferenceEngine:
    """The dlib engine behind this service's inference boundary.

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
        the readiness endpoint promises once this returns. It goes through the
        *configured* detector — a CNN that loads but cannot run (broken weights,
        a dlib built without the network it needs) has to fail here, not on the
        first photo a job sends — so its image must be one that detector
        accepts, not the convenient 1x1 that only HOG accepts.
        """
        if self._initialized:
            return

        try:
            import face_recognition

            face_recognition.face_locations(
                np.zeros((_PROBE_IMAGE_PX, _PROBE_IMAGE_PX, 3), dtype=np.uint8),
                model=self._detection_model,
            )
        except Exception as exc:
            # Names the probe, not the weights: the import above may have
            # succeeded and the model still be unable to run, and a reader acts
            # on which of the two failed.
            raise InferenceError(
                f"the dlib face engine failed its startup probe "
                f"(detection={self._detection_model}): {exc}"
            ) from exc

        self._face_recognition = face_recognition
        self._initialized = True
        logger.info("dlib face engine ready (detection=%s)", self._detection_model)

    def detect(self, image: np.ndarray) -> list[DetectedFace]:
        """Detect every face in a decoded image and embed each one.

        ``image`` must be ``HxWx3`` RGB — the model's own colour order. Anything
        that is not exactly that raises ``InferenceError``; a BGR array is not
        detected as such and is not converted, so it must not be passed here.
        Faces keep the order the detector returned them in, and each is embedded
        independently, so one face's failure never leaves another face's vector
        behind.
        """
        face_recognition = self._require_initialized()
        image = _require_rgb_image(image)

        try:
            locations = face_recognition.face_locations(image, model=self._detection_model)
        except Exception as exc:
            raise InferenceError(f"face detection failed: {exc}") from exc

        if not locations:
            return []

        try:
            encodings = face_recognition.face_encodings(
                image,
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
                )
            )
        return faces

    def embed(self, image: np.ndarray, bbox: BBox) -> np.ndarray:
        """Embed the single face inside a known box.

        ``image`` carries the same requirement as in :meth:`detect`: ``HxWx3``,
        RGB, already decoded. The signup path knows where its face is, so nothing
        is searched for here.
        """
        face_recognition = self._require_initialized()
        image = _require_rgb_image(image)

        try:
            encodings = face_recognition.face_encodings(
                image,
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


def _require_rgb_image(image: Any) -> np.ndarray:
    """The decoded image, checked for shape and taken as RGB.

    Only ``HxWx3`` can be verified; the colour order cannot — which is exactly why
    nothing here guesses it. A blue-dominant RGB photo and a BGR one are
    indistinguishable to any inspection, so swapping on a guess would silently
    corrupt the embedding of whichever case the guess gets wrong. Whoever decodes
    the bytes converts to RGB and passes RGB in.
    """
    try:
        array = np.asarray(image)
    except (TypeError, ValueError) as exc:
        raise InferenceError(f"image is not an array: {type(image).__name__}") from exc

    if array.ndim != 3 or array.shape[2] != 3:
        raise InferenceError(f"expected an HxWx3 image, got shape {array.shape}")

    return array


def _checked_vector(embedding: Any, dim: int) -> np.ndarray:
    """The library's vector, validated, L2-normalised and cast to float32.

    A wrong-sized, non-finite or zero vector is a failure of the job, never
    something to log and drop: silently skipping it would leave a face in the
    photo that the index never heard about.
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

    # The norm is checked, not just finiteness: dividing an all-zero vector by
    # the epsilon would hand the index a vector with no direction, and cosine
    # distance against it is undefined.
    norm = float(np.linalg.norm(vector))
    if norm == 0.0:
        raise InferenceError("the model returned a zero-norm embedding")

    return (vector / norm).astype(np.float32)
