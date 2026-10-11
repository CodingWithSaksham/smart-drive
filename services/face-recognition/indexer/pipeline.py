"""Decode one event photo and embed every face in it.

The stage between retrieval and matching: the storage adapter hands over an
object's bytes, and this module takes them the rest of the way to per-face
embeddings — decoded once, detected once, one vector per face found. It persists
nothing, logs nothing and returns no pixels: what leaves is a box and a vector
per face, and zero faces is a valid answer rather than a failure.

Three decisions hold it together.

* **This is the layer that decodes** (R45). The storage adapter returns bytes and
  has no business decoding, so the decode-failure type lives here, where the
  decode is.
* **The engine takes RGB, so the conversion happens here** (R19). ``cv2.imdecode``
  hands back BGR, and a BGR array and a blue-dominant RGB one cannot be told
  apart by inspection — the channel-mean guess that was deleted from the engine
  got the common portrait wrong and corrupted the embedding without saying so.
  The conversion is therefore unconditional: no heuristic, and no second opinion
  from the engine, which cannot detect that a swap happened.
* **The pixel cap is checked before the decode, not after it** (R38). The byte
  cap bounds the file; it does not bound what the file expands to, and a
  few-hundred-KB PNG can decode to gigabytes. ``PIL.Image.open`` parses the
  header and stops, so it answers the declared size without allocating the
  raster; the decoded shape is checked again afterwards, because the header is
  attacker-controlled and the decode is not.

The failures this module *authors* are typed, each with a machine-readable
``code`` and a class-level ``permanent`` — the shape ``s3/storage.py`` and
``schemas/messages.py`` already use, mirrored here rather than imported because
this is a different layer. The failures it merely passes along reach the caller
as themselves: a failure raised underneath, by Pillow, cv2, numpy or the engine,
is not this stage's to type.

The engine's own ``InferenceError`` is **not** re-raised as a member of this
family: it is the engine's to report, and the consumer classifies by the type it
caught. Its polarity is *transient*, and that is a decision rather than a
default. Inference fails for reasons that are often about the worker rather than
the photo — memory pressure under ``worker_concurrency``, an internal library
failure — and the same photo may well succeed on another attempt, on this pod or
another. Marking it permanent would discard a user's event photo on evidence
about the machine, while a retry that genuinely cannot succeed exhausts the
redrive policy and lands in the DLQ, where a person sees it. That is the same
asymmetry :class:`~s3.storage.TransientStorageError` documents for a request
that never completed.
"""

from __future__ import annotations

import io
from typing import TYPE_CHECKING, ClassVar

import cv2
import numpy as np
from PIL import Image, UnidentifiedImageError

from indexer.inference import EMBEDDING_DIM

if TYPE_CHECKING:
    from config import Config
    from indexer.inference import DetectedFace, InferenceEngine


class PipelineError(Exception):
    """Base of every failure this stage reports.

    ``code`` is the stable, machine-readable name a consumer records — it is
    what a terminal ``failed`` result carries in its ``error`` field — and the
    message is for a human and is never parsed. Neither ever carries image
    bytes, a crop or a vector.

    ``permanent`` is a class attribute and it holds for the whole family: bytes
    that will not decode, a header past the pixel cap and a vector the index
    cannot hold all answer the same way when the message is delivered again, so
    a consumer classifies by the type it caught and deletes the message instead
    of retrying it. The one failure that *is* worth another delivery is not a
    member — it is the engine's own ``InferenceError``, whose polarity the
    module docstring records.
    """

    code: ClassVar[str] = "pipeline_error"
    permanent: ClassVar[bool] = True


class InvalidImageError(PipelineError):
    """The bytes are not an image this service can decode."""

    code = "invalid_image"


class ImageTooManyPixelsError(PipelineError):
    """The image is over ``max_image_pixels`` — as declared, or as decoded."""

    code = "image_too_many_pixels"


class InvalidEmbeddingError(PipelineError):
    """The engine answered with a vector the index cannot hold."""

    code = "invalid_embedding"


def detect_faces(
    image_bytes: bytes, *, engine: InferenceEngine, settings: Config
) -> list[DetectedFace]:
    """Every face in ``image_bytes``, each with its own embedding.

    The bytes come from object storage and are already bounded by its byte cap;
    what this adds is the bound on what they expand to. The image is decoded,
    converted to RGB — the only colour order the engine takes — and handed to
    ``engine.detect`` once, which finds every face and embeds each one. The faces
    keep the engine's order and its ``index``, the face's ordinal within the
    photo, which is the value the result contract refers to.

    Zero faces is a valid outcome: the caller publishes a completed result with
    no matches. Every failure this stage authors is typed — see
    :class:`PipelineError`. The engine's own ``InferenceError`` propagates
    untouched, as does anything raised underneath it.
    """
    image = _decode_rgb(image_bytes, settings)
    try:
        # The raster is the largest thing this function holds, and a traceback
        # keeps this frame — and every local in it — alive for as long as
        # anything holds the exception. Unbinding the name here means a failed
        # job does not pin a bitmap the size of the pixel cap while whoever
        # classifies the failure still holds it. (The engine's own frames may
        # still hold it on the way out; that is the engine's to fix, not this
        # call's.)
        return _checked_faces(engine.detect(image))
    finally:
        del image


# ponytail: the two functions below are a deliberate copy of api/signup.py's
# `_check_declared_pixels` and `_decode_rgb` (R49) — the same reasoning, with
# this layer's failure vocabulary: signup's failures become HTTP statuses and
# these are the permanent/transient split the queue consumer acts on, so sharing
# them would need a mapping layer on both sides for two call sites. Ceiling:
# extract when a third decoder appears, or the first time one of the two guards
# changes without the other — whichever is sooner.
def _check_declared_pixels(data: bytes, settings: Config) -> None:
    """Refuse an image whose header already declares too many pixels to decode.

    ``PIL.Image.open`` parses the header and stops: it answers the declared size
    without allocating the raster, so this is the check that makes the pixel cap
    a refusal rather than a measurement. The byte cap bounds the file, not what
    it expands to, and a small, highly compressed file is exactly the shape a
    decompression bomb has.

    A file Pillow will not open is left to cv2, which is the authority on what
    "not an image" means — an unrecognised format is not this check's failure to
    report.
    """
    try:
        with Image.open(io.BytesIO(data)) as image:
            width, height = image.size
    except Image.DecompressionBombError as exc:
        raise ImageTooManyPixelsError(
            f"the image declares more pixels than the {settings.max_image_pixels} limit"
        ) from exc
    except (UnidentifiedImageError, OSError, ValueError):
        return

    if width * height > settings.max_image_pixels:
        raise ImageTooManyPixelsError(
            f"the image declares {width}x{height} pixels, "
            f"over the {settings.max_image_pixels} limit"
        )


def _decode_rgb(data: bytes, settings: Config) -> np.ndarray:
    """The bytes decoded to ``HxWx3`` RGB, the only colour order the engine takes.

    The declared size is checked first, so an oversize image is refused before a
    decoder allocates its raster; the decoded shape is checked again, since the
    header is attacker-controlled and the decoder's answer is the one that
    cannot be lied about.

    ``cv2.imdecode`` answers ``None`` for bytes it cannot read instead of
    raising, and raises for an empty buffer, so "not an image" is a check on
    both. ``IMREAD_COLOR`` fixes the shape — a grayscale or four-channel file
    becomes the three-channel image the engine requires — and the BGR it hands
    back is converted here, unconditionally.
    """
    _check_declared_pixels(data, settings)

    try:
        decoded = cv2.imdecode(np.frombuffer(data, dtype=np.uint8), cv2.IMREAD_COLOR)
    except cv2.error as exc:
        raise InvalidImageError("the object is not a decodable image") from exc

    if decoded is None or decoded.size == 0:
        raise InvalidImageError("the object is not a decodable image")

    height, width = decoded.shape[:2]
    if height * width > settings.max_image_pixels:
        raise ImageTooManyPixelsError(
            f"the image is {width}x{height} pixels, over the {settings.max_image_pixels} limit"
        )

    return cv2.cvtColor(decoded, cv2.COLOR_BGR2RGB)


def _checked_faces(faces: list[DetectedFace]) -> list[DetectedFace]:
    """The engine's faces, each checked for a vector the index can compare.

    The engine validates its own output, but this stage does not own the engine
    it is handed — and a vector the matching step cannot compare is a failed
    job, not a face without a match. Every face is checked, not only the first,
    and the answers are returned together or not at all: dropping a bad vector
    would leave a shorter result whose remaining vectors no longer line up with
    the face indexes it reports, which is a match against the wrong person.

    The vectors are not rewritten here. The engine's output is already the
    artefact the index compares; re-deriving it would be a second definition of
    what a stored vector means, for nothing.
    """
    for face in faces:
        try:
            vector = np.asarray(face.embedding, dtype=np.float64)
        except (TypeError, ValueError) as exc:
            raise InvalidEmbeddingError(
                f"the engine returned no numeric vector: {type(face.embedding).__name__}"
            ) from exc

        if vector.shape != (EMBEDDING_DIM,):
            raise InvalidEmbeddingError(
                f"expected a {EMBEDDING_DIM}-D embedding, got shape {vector.shape}"
            )
        if not np.isfinite(vector).all():
            raise InvalidEmbeddingError("the engine returned a non-finite embedding")
        # A zero vector has no direction, so cosine distance against it is
        # undefined: the index must never hold one.
        if not vector.any():
            raise InvalidEmbeddingError("the engine returned a zero-norm embedding")

    return faces
