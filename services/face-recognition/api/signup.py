"""The signup flow: validate one uploaded photo, embed its one face, store the vector.

One face, or nothing happens. A photo holding no face — or more than one — is a
refused registration, and the flow never picks a face out of several: "which of
these people is the user" is not a question a registration may answer on the
user's behalf.

The checks run in the order of their cost. The byte limit is applied while
reading, the decode and the pixel cap come next, and the engine is not reached
until the bytes are known to be an image of an acceptable size — a rejected
upload costs one read, not a detection pass.

Nothing here belongs to a web layer: the flow takes an ``UploadFile`` and a user
id and answers with a :class:`RegistrationResult`, or raises a
:class:`SignupError` carrying a machine-readable ``code`` for the route to map.
No image, crop or vector is logged, returned or persisted — only the vector
reaches the repository, and the vector is not the image.

The upload is closed here, whatever happened: this module is the only thing that
reads it, so it is the thing that releases it.
"""

from __future__ import annotations

import logging
from dataclasses import dataclass
from typing import TYPE_CHECKING

import cv2
import numpy as np
from sqlalchemy.exc import SQLAlchemyError

from database.repositories import upsert_embedding
from indexer.inference import EMBEDDING_DIM, InferenceError

if TYPE_CHECKING:
    from typing import Any, ClassVar
    from uuid import UUID

    from sqlalchemy.ext.asyncio import AsyncSession
    from starlette.datastructures import UploadFile

    from config import Config
    from indexer.inference import DetectedFace, InferenceEngine

logger = logging.getLogger(__name__)

_BYTES_PER_MB = 1024 * 1024


class SignupError(Exception):
    """Base of every failure this flow reports.

    ``code`` is the stable, machine-readable name the route maps to a response;
    the message is for a human and is never parsed. Neither ever carries image
    bytes, a crop or a vector.

    The failures are typed rather than one class with a code argument so a
    caller may catch a family — "the request was bad" — without matching on
    strings, while a caller that wants the exact reason reads ``code``.
    """

    code: ClassVar[str] = "registration_failed"


class ImageTooLargeError(SignupError):
    """The upload is over the configured byte limit and was not read past it."""

    code = "image_too_large"


class ImageTooManyPixelsError(SignupError):
    """The decoded image is over the configured pixel cap.

    The cap exists so a small compressed file cannot expand into an unbounded
    bitmap.
    """

    code = "image_too_many_pixels"


class UnreadableImageError(SignupError):
    """The bytes are not an image this service can decode."""

    code = "unreadable_image"


class NoFaceDetectedError(SignupError):
    """The image holds no detectable face, so there is nothing to register."""

    code = "no_face_detected"


class MultipleFacesDetectedError(SignupError):
    """The image holds more than one face, so no one of them is the user."""

    code = "multiple_faces_detected"


class InvalidEmbeddingError(SignupError):
    """The engine returned a vector the index cannot hold."""

    code = "invalid_embedding"


class InferenceFailedError(SignupError):
    """The engine itself failed, as distinct from finding no face.

    A server-side failure rather than a bad photo: the upload may well be fine
    and the model unavailable, which is a different response from a rejection.
    """

    code = "inference_failed"


class PersistenceFailedError(SignupError):
    """The embedding could not be stored, so no registration happened."""

    code = "persistence_failed"


@dataclass(frozen=True)
class RegistrationResult:
    """What a successful registration stored.

    Deliberately not the embedding and not the image: the vector stays in the
    index, and what leaves this service is the user id plus the identity of the
    vector stored under it. The triple is what the row now records, so a client
    can tell that a re-registration is needed after a model or preprocessing
    change.
    """

    user_id: UUID
    model_name: str
    model_version: str
    preprocessing_version: str


async def register_face(
    upload: UploadFile,
    *,
    user_id: UUID,
    engine: InferenceEngine,
    session: AsyncSession,
    settings: Config,
) -> RegistrationResult:
    """Register ``user_id``'s face from ``upload`` and return what was stored.

    The upload must hold exactly one detectable face. It is read no further than
    the configured size limit, decoded to RGB — the engine's only colour order —
    checked against the pixel cap, and passed to ``engine.detect``; the one
    vector that comes back is validated and written through ``upsert_embedding``,
    which commits its own write. This flow returns only after that write has
    returned, so a returned :class:`RegistrationResult` means a durable row.

    Every failure raises a :class:`SignupError`; the upload is closed on the way
    out either way. ``settings`` is passed in rather than read from the module
    singleton so the caller — and a test — decides which limits apply.
    """
    try:
        data = await _read_within_limit(upload, settings)
        image = _decode_rgb(data, settings)
        face = _one_face(engine, image)
        embedding = _checked_embedding(face.embedding)
        await _store(session, user_id, embedding, settings)
    finally:
        await upload.close()

    logger.info("stored face embedding for user %s", user_id)
    return RegistrationResult(
        user_id=user_id,
        model_name=settings.face_model_name,
        model_version=settings.face_model_version,
        preprocessing_version=settings.face_preprocessing_version,
    )


async def _read_within_limit(upload: UploadFile, settings: Config) -> bytes:
    """The upload's bytes, except that reading stops one byte past the limit.

    The bound is what makes the size check a refusal rather than a measurement:
    an upload of several gigabytes is never pulled into memory to be told it is
    too big, and the single byte read past the limit is enough to know it is
    over.
    """
    limit = settings.max_image_size_mb * _BYTES_PER_MB
    data = await upload.read(limit + 1)
    if len(data) > limit:
        raise ImageTooLargeError(
            f"the uploaded image is over the {settings.max_image_size_mb} MB limit"
        )
    return data


def _decode_rgb(data: bytes, settings: Config) -> np.ndarray:
    """The upload decoded to ``HxWx3`` RGB, the only colour order the engine takes.

    ``cv2.imdecode`` answers ``None`` for bytes it cannot read instead of
    raising, so "not an image" is a check. ``IMREAD_COLOR`` fixes the shape —
    a grayscale or four-channel file becomes the three-channel image the engine
    requires — and the BGR it hands back is converted here, unconditionally. The
    engine does not convert and cannot tell that a swap happened, so a guess
    here would change the embedding without saying so.
    """
    try:
        decoded = cv2.imdecode(np.frombuffer(data, dtype=np.uint8), cv2.IMREAD_COLOR)
    except cv2.error as exc:
        raise UnreadableImageError("the uploaded file is not a decodable image") from exc

    if decoded is None or decoded.size == 0:
        raise UnreadableImageError("the uploaded file is not a decodable image")

    height, width = decoded.shape[:2]
    if height * width > settings.max_image_pixels:
        raise ImageTooManyPixelsError(
            f"the image is {width}x{height} pixels, over the {settings.max_image_pixels} limit"
        )

    return cv2.cvtColor(decoded, cv2.COLOR_BGR2RGB)


def _one_face(engine: InferenceEngine, image: np.ndarray) -> DetectedFace:
    """The single face in ``image``, or the failure that says why there is not one.

    Exactly one is required, and none is chosen: with two faces in the photo,
    storing either one is a coin flip on who the user is. The count is the only
    thing reported back — where the faces were is not.
    """
    try:
        faces = engine.detect(image)
    except InferenceError as exc:
        raise InferenceFailedError("the face engine could not process the image") from exc

    if not faces:
        raise NoFaceDetectedError("no face was detected in the uploaded image")
    if len(faces) > 1:
        raise MultipleFacesDetectedError(
            f"{len(faces)} faces were detected; a registration requires exactly one"
        )
    return faces[0]


def _checked_embedding(embedding: Any) -> np.ndarray:
    """The detected vector, checked for the shape and values the index stores.

    The engine validates its own output, but this flow does not own the engine
    it is handed. A vector the column cannot hold must fail here, as a rejected
    registration, rather than after a round trip that leaves the caller with no
    idea what was stored.
    """
    try:
        vector = np.asarray(embedding, dtype=np.float64)
    except (TypeError, ValueError) as exc:
        raise InvalidEmbeddingError(
            f"the engine returned no numeric vector: {type(embedding).__name__}"
        ) from exc

    if vector.shape != (EMBEDDING_DIM,):
        raise InvalidEmbeddingError(
            f"expected a {EMBEDDING_DIM}-D embedding, got shape {vector.shape}"
        )
    if not np.isfinite(vector).all():
        raise InvalidEmbeddingError("the engine returned a non-finite embedding")

    return vector


async def _store(
    session: AsyncSession, user_id: UUID, embedding: np.ndarray, settings: Config
) -> None:
    """Write the vector, and return only once the repository has committed it.

    ``upsert_embedding`` owns its commit (ruling R26) and replaces the user's
    previous row in the same statement, so a second registration is a
    replacement rather than a duplicate. Nothing is wrapped around it: an outer
    transaction would turn the returned success into a promise about a commit
    that has not happened yet.
    """
    try:
        await upsert_embedding(
            session,
            user_id,
            embedding,
            model_name=settings.face_model_name,
            model_version=settings.face_model_version,
            preprocessing_version=settings.face_preprocessing_version,
        )
    except SQLAlchemyError as exc:
        raise PersistenceFailedError("the embedding could not be stored") from exc
