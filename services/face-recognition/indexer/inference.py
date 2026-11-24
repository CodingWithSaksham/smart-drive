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
from typing import TYPE_CHECKING, Any, Literal

import numpy as np

if TYPE_CHECKING:
    from types import ModuleType

logger = logging.getLogger(__name__)

EMBEDDING_DIM = 128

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

# The longest side a photo is shrunk to before detection. dlib's CNN upsamples
# once by default, so a 12 MP phone photo would run at ~48 MP: out of memory on a
# 16 GB T4, or past the worker's job timeout, and so retried into the DLQ. At
# this size a face of ~40 px is still found. It is part of what a stored vector
# means, so changing it is a new `face_preprocessing_version`.
# shortcut: one fixed side for every photo; make it a setting if crowd shots lose small faces.
_MAX_DETECTION_SIDE = 2048


class InferenceError(RuntimeError):
    """The one failure type this boundary raises.

    A ``RuntimeError`` because none of these are programming errors: the model
    did not load, the library raised, or a vector came back that cannot be
    trusted in the index.
    """


@dataclass(frozen=True)
class DetectedFace:
    """One face found in one photo.

    One field, because one field is all anything reads. A face used to carry its
    ordinal within the photo and the box the detector returned it in; neither had
    a reader outside these tests. There is no ``face_index`` column in the
    schema and no face ordinal in ``ResultMessage``, so the ordinal was a claim
    about a contract that does not exist — and the box was only ever asserted
    against itself. What a face keeps is the vector, and the order of the list it
    arrives in is what carries the ordinal for anything that wants one.
    """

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
        self._face_recognition: ModuleType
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
        image = _bound_detection_size(_require_rgb_image(image))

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

        return [
            DetectedFace(embedding=_checked_vector(encoding, self._embedding_dim))
            for encoding in encodings
        ]

    def _require_initialized(self) -> ModuleType:
        """The library handle, or the failure that says why there is none."""
        if not self._initialized:
            raise InferenceError("the face engine is not initialized — call initialize() first")
        return self._face_recognition


def _bound_detection_size(image: np.ndarray) -> np.ndarray:
    """``image`` itself, or a copy shrunk so its longest side is the detection bound.

    Detection and encoding both run on the result, so the boxes the detector
    returns are boxes in the image the encoder reads.
    """
    height, width = image.shape[:2]
    longest = max(height, width)
    if longest <= _MAX_DETECTION_SIDE:
        return image

    import cv2  # lazy, like the model: importing this module stays free

    scale = _MAX_DETECTION_SIDE / longest
    size = (max(1, round(width * scale)), max(1, round(height * scale)))  # cv2 takes (w, h)
    return cv2.resize(image, size, interpolation=cv2.INTER_AREA)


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


class InvalidVectorError(ValueError):
    """A vector the index may not hold, and the reason it may not.

    Raised by :func:`check_index_vector` and meant to be caught and re-raised.
    Three layers refuse the same vectors — this engine before it hands one out,
    the event pipeline before it matches, the registration flow before it writes
    — and each raises *its own* failure type, because that is what the layer
    above classifies: the API turns a signup failure into an HTTP status, the
    pipeline's family carries the code and the polarity the queue consumer acts
    on, and this boundary reports one type for everything it cannot do. The
    types stay separate deliberately; the rule does not.
    """


def check_index_vector(embedding: Any, *, dim: int) -> np.ndarray:
    """``embedding`` as the vector the index may hold, or a refusal saying why not.

    **This rule used to be written out three times**, character for character,
    in this module, in ``indexer/pipeline.py`` and in ``api/signup.py`` — with
    three exception types and, as it turned out, two wordings: this copy said
    "the model returned", the other two "the engine returned". That drift is
    what duplication of a rule produces, and the copies carried notes pointing
    at each other rather than one home. The home is here rather than a module of
    its own because ``EMBEDDING_DIM`` is here and both other layers already
    import it from here: the rule is about the width the engine produces and
    the column stores.

    The caller's exception type is the caller's business, so this raises one
    type of its own and each layer maps it. The message is this function's,
    because the message names the value that was refused and the bound it missed
    — a layer that wrote its own would be free to disagree with the check.

    **The answer is the float64 the numbers arrived as; the third clause is
    evaluated on the float32 of that same value.** That float32 is what the
    other two layers need the clause to be about: the registration flow's answer
    is written to the column, and the pipeline's is the parameter of the
    comparison, which pgvector casts to the column's ``vector(128)`` before it
    measures anything — so in both cases it is the float32 that decides whether
    the distance has a meaning at all. The distinction is measured, against the
    deployment's pgvector (0.8.7): an all-1e-30 ``vector(128)`` sits 0 away from
    all forty dlib-shaped unit vectors it was queried with — a perfect match
    with every face in the index — and NaN away from itself. Every element of it
    survives the cast as a non-zero float32, so ``not stored.any()`` keeps it;
    what does not survive is the squares, which is why the norm is the test: it
    is 0 exactly on that row, and 1.1e-21 at 1e-22, where the distances come
    back right. A vector with no direction must never reach the index — cosine
    distance against one is undefined, so a row that cannot be compared is a
    face that either matches everyone or matches nobody, with nothing written
    down to say which.

    **The engine layer hands on something else, and there the clause is
    stricter than either consumer needs.** :func:`_checked_vector` L2-normalises
    what this returns, so the float32 *it* hands on is a unit vector whenever
    the normalisation succeeded: the all-1e-30 vector above normalises, in
    float64, to a perfectly comparable unit vector that could be stored and
    queried with, and this rule refuses it anyway — measured, the float32 norm
    is 0.0 from about 1e-23 per element downwards, where the squares underflow,
    while dlib's encodings are O(1). That is deliberate: one rule with one home
    is what this function is for, and a second, laxer copy for the one layer
    that does not need the clause is the duplication this docstring records. The
    direction of the inaccuracy is the safe one — the clause refuses a strict
    superset of what could be stored or compared, so nothing an engine hands on
    is a vector the index may not take. It is also what keeps
    :func:`_checked_vector`'s division defined: what it normalises has already
    been found to have a direction.
    """
    try:
        vector = np.asarray(embedding, dtype=np.float64)
    except (TypeError, ValueError) as exc:
        raise InvalidVectorError(
            f"the engine returned no numeric vector: {type(embedding).__name__}"
        ) from exc

    if vector.shape != (dim,):
        raise InvalidVectorError(f"expected a {dim}-D embedding, got shape {vector.shape}")

    if not np.isfinite(vector).all():
        raise InvalidVectorError("the engine returned a non-finite embedding")

    if float(np.linalg.norm(vector.astype(np.float32))) == 0.0:
        raise InvalidVectorError("the engine returned a zero-norm embedding")

    return vector


def _checked_vector(embedding: Any, dim: int) -> np.ndarray:
    """The library's vector, validated, L2-normalised and cast to float32.

    A wrong-sized, non-finite or zero vector is a failure of the job, never
    something to log and drop: silently skipping it would leave a face in the
    photo that the index never heard about. The rule is
    :func:`check_index_vector`'s — one copy, above — and what this adds is the
    normalisation and this boundary's failure type, because a caller of the
    engine has learned to catch one type and this is it.

    **The shared rule's norm clause is evaluated before the normalisation
    below, on the vector as the library returned it** — not on the float32 this
    returns, which is what a caller stores. For this layer that makes the clause
    stricter than the column needs; the shared docstring records why it is kept
    that way rather than special-cased, and the order is what matters here: the
    division below only ever runs on a vector the clause has already found to
    have a direction, so its divisor is non-zero by construction.
    """
    try:
        vector = check_index_vector(embedding, dim=dim)
    except InvalidVectorError as exc:
        raise InferenceError(str(exc)) from exc

    return (vector / float(np.linalg.norm(vector))).astype(np.float32)
