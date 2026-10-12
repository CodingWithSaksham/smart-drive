"""Decode one event photo and embed every face in it.

The stage between retrieval and matching: the storage adapter hands over an
object's bytes, and this module takes them the rest of the way to per-face
embeddings — decoded once, detected once, one vector per face found. It persists
nothing, logs nothing and returns no pixels: what leaves is a box and a vector
per face, and zero faces is a valid answer rather than a failure.

The decode itself is shared. Bytes to a bounded ``HxWx3`` RGB raster lives in
:mod:`imaging.decode`, which the signup upload calls too — neither layer may
import the other, and the guards in it had already changed once, which is the
trigger the two copies carried (R49). What stays here is the translation: the
shared failures become this stage's types, whose codes and ``permanent`` flags
are what the queue consumer classifies. And the engine is handed RGB because the
engine takes nothing else (R19): the conversion is unconditional and lives at
the decode, with no heuristic that could get a portrait wrong.

The failures this module *authors* are typed, each with a machine-readable
``code`` and a class-level ``permanent`` — the shape ``s3/storage.py`` and
``schemas/messages.py`` already use, mirrored here rather than imported because
this is a different layer. Undecodable bytes, a size that could not be
established, a header past the pixel cap and a vector the index cannot hold all
answer the same way when the message is delivered again, so a consumer
classifies by the type it caught and deletes the message instead of retrying it
(R45). The failures it merely passes along reach the caller as themselves: a
failure raised underneath, by Pillow, cv2, numpy or the engine, is not this
stage's to type.

Two failures are worth another delivery, and neither is a property of the photo.
The decode's is :class:`DecoderOutOfMemoryError`, which says so with
``permanent = False`` — the raster would not fit beside whatever else this
worker was already holding, and the same bytes may decode on a less-loaded one.
The other is the engine's own ``InferenceError``, which is **not** re-raised as
a member of this family: it is the engine's to report, and the consumer
classifies by the type it caught. Its polarity is *transient*, and that is a
decision rather than a default. Inference fails for reasons that are often about
the worker rather than the photo — memory pressure under ``worker_concurrency``,
an internal library failure — and the same photo may well succeed on another
attempt, on this pod or another. Marking either one permanent would discard a
user's event photo on evidence about the machine, while a retry that genuinely
cannot succeed exhausts the redrive policy and lands in the DLQ, where a person
sees it. That is the same asymmetry :class:`~s3.storage.TransientStorageError`
documents for a request that never completed.
"""

from __future__ import annotations

from typing import TYPE_CHECKING, ClassVar

import numpy as np

from imaging.decode import (
    DecoderOutOfMemory,
    TooManyPixels,
    UndecodableImage,
    UnknownImageSize,
    decode_rgb,
)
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

    ``permanent`` is a class attribute and it holds for the whole family except
    where a member overrides it: bytes that will not decode, a size that cannot
    be established, a header past the pixel cap and a vector the index cannot
    hold all answer the same way when the message is delivered again, so a
    consumer classifies by the type it caught and deletes the message instead of
    retrying it. :class:`DecoderOutOfMemoryError` is the member that does not,
    and the engine's own ``InferenceError`` — whose polarity the module docstring
    records — is not a member at all.
    """

    code: ClassVar[str] = "pipeline_error"
    permanent: ClassVar[bool] = True


class InvalidImageError(PipelineError):
    """The bytes are not an image this service can decode."""

    code = "invalid_image"


class UnknownImageSizeError(PipelineError):
    """The image's size could not be established, so its pixels cannot be bounded.

    Not :class:`InvalidImageError`: the bytes may decode perfectly well in a
    format the header parser does not read. The job fails because a raster that
    cannot be bounded before it exists is one no limit applies to — a refusal
    about what could be measured, not about what could be read.
    """

    code = "unknown_image_size"


class ImageTooManyPixelsError(PipelineError):
    """The image is over ``max_image_pixels`` — as declared, or as decoded."""

    code = "image_too_many_pixels"


class InvalidEmbeddingError(PipelineError):
    """The engine answered with a vector the index cannot hold."""

    code = "invalid_embedding"


class DecoderOutOfMemoryError(PipelineError):
    """The decoder could not allocate the raster — the machine's failure, not the photo's.

    The one member of this family that says ``permanent = False``, the shape
    :class:`~s3.storage.TransientStorageError` sets: the same bytes may decode on
    a worker holding fewer rasters, so the message is left for redelivery
    instead of being deleted on a verdict about the file.
    """

    code = "decoder_out_of_memory"
    permanent = False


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
        # anything holds the exception. Unbinding the name here takes this frame
        # out of that chain: the frames inside the engine, and inside
        # face_recognition below it, hold the array as an argument and cannot be
        # cleared from here, so the raster lives exactly as long as whoever
        # catches the failure keeps it. That owner is the consumer that
        # classifies the exception, and it must classify and drop rather than
        # accumulate what it caught.
        return _checked_faces(engine.detect(image))
    finally:
        del image


def _decode_rgb(data: bytes, settings: Config) -> np.ndarray:
    """The object decoded to ``HxWx3`` RGB — the shared decode, in this layer's words.

    The decode and the order that makes the pixel cap a refusal rather than a
    measurement live in :mod:`imaging.decode`, which defines no code and no
    polarity of its own. What belongs here is the translation into this stage's
    failures: an unreadable body, a size nothing could establish, and a raster
    over the cap — all permanent — plus the allocation that failed, which is the
    one that is not, and is the reason the polarity is decided here rather than
    there. The pixel-cap messages are the shared module's, because they name the
    dimensions that made the refusal.
    """
    try:
        return decode_rgb(data, max_image_pixels=settings.max_image_pixels)
    except UndecodableImage as exc:
        raise InvalidImageError("the object is not a decodable image") from exc
    except UnknownImageSize as exc:
        raise UnknownImageSizeError("the object's size could not be established") from exc
    except TooManyPixels as exc:
        raise ImageTooManyPixelsError(str(exc)) from exc
    except DecoderOutOfMemory as exc:
        raise DecoderOutOfMemoryError("the image could not be decoded on this worker") from exc


def _checked_faces(faces: list[DetectedFace]) -> list[DetectedFace]:
    """The engine's faces, each checked for a vector the index can compare.

    The engine validates its own output, but this stage does not own the engine
    it is handed — and a vector the matching step cannot compare is a failed
    job, not a face without a match. Every face is checked, not only the first,
    and the answers are returned together or not at all: dropping a bad vector
    would leave a shorter result whose remaining vectors no longer line up with
    the face indexes it reports, which is a match against the wrong person.

    The check is on the vector's values, not on the object carrying them.
    ``np.asarray`` converts a copy to read the numbers, and the engine's own
    object is what comes back: a vector handed over as a plain list of floats
    passes the same check as an array does, and is not rewritten into one.
    Re-establishing the engine's declared types here would be machinery for an
    engine that has already broken its own contract, and an engine that returns
    something which is not a face at all raises its own ``AttributeError`` from
    this loop rather than a failure of this module's — the declared return type
    rules that out, and it is not papered over.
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
        # A vector with no direction must never reach the index: cosine distance
        # against one is undefined, and a row that cannot be compared is a face
        # that either matches everyone or matches nobody, with nothing written
        # down to say which. The check is on the value the column will hold,
        # float32 — not on the float64 the numbers arrived as — because
        # pgvector's arithmetic is float32 too, and a row whose squares underflow
        # in that precision is one whose distances stop being distances.
        #
        # What the check has to be, measured against the deployment's pgvector
        # (0.8.7): an all-1e-30 `vector(128)` sits 0 away from all forty
        # dlib-shaped unit vectors it was queried with — a perfect match with
        # every face in the index — and NaN away from itself. Every element of it
        # survives the cast as a non-zero float32, so `not stored.any()` keeps
        # it; what does not survive is the squares, which is why the norm is the
        # test — it is 0 exactly there, and 1.1e-21 at 1e-22, where the distances
        # come back right. That is the same rule
        # ``indexer.inference._checked_vector`` applies before it normalises.
        stored = vector.astype(np.float32)
        if float(np.linalg.norm(stored)) == 0.0:
            raise InvalidEmbeddingError("the engine returned a zero-norm embedding")

    return faces
