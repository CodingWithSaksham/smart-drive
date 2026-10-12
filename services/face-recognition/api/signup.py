"""The signup flow: validate one uploaded photo, embed its one face, store the vector.

One face, or nothing happens. A photo holding no face — or more than one — is a
refused registration, and the flow never picks a face out of several: "which of
these people is the user" is not a question a registration may answer on the
user's behalf.

The checks run in the order of their cost. The byte limit is applied while
reading, the decode and the pixel cap come next, and the engine is not reached
until the bytes are known to be an image of an acceptable size — a rejected
upload costs one read, not a detection pass.

The two expensive steps are blocking calls into C — ``cv2.imdecode`` and dlib's
detector — and this module runs both on a thread rather than on the event loop.
This process answers the deployment's probes on that loop, and a registration
that held it would make every other request wait for one photo, including the
probe whose timeout can restart the container.

Nothing here belongs to a web layer: the flow takes an ``UploadFile`` and a user
id and answers with a :class:`RegistrationResult`, or raises a
:class:`SignupError` carrying a machine-readable ``code`` for the route to map.
No image, crop or vector is logged, returned or persisted — only the vector
reaches the repository, and the vector is not the image.

The upload is closed here, whatever happened: this module is the only thing that
reads it, so it is the thing that releases it.
"""

from __future__ import annotations

import asyncio
import logging
from dataclasses import dataclass
from typing import TYPE_CHECKING

import numpy as np
from sqlalchemy.exc import SQLAlchemyError

from api.exceptions import (
    DecoderOutOfMemoryError,
    ImageTooLargeError,
    ImageTooManyPixelsError,
    InferenceFailedError,
    InvalidEmbeddingError,
    MultipleFacesDetectedError,
    NoFaceDetectedError,
    PersistenceFailedError,
    UnknownImageSizeError,
    UnreadableImageError,
)
from database.repositories import upsert_embedding
from imaging.decode import (
    DecoderOutOfMemory,
    TooManyPixels,
    UndecodableImage,
    UnknownImageSize,
    decode_rgb,
)
from indexer.inference import EMBEDDING_DIM, InferenceError

if TYPE_CHECKING:
    from typing import Any
    from uuid import UUID

    from sqlalchemy.ext.asyncio import AsyncSession
    from starlette.datastructures import UploadFile

    from config import Config
    from indexer.inference import DetectedFace, InferenceEngine

logger = logging.getLogger(__name__)


@dataclass(frozen=True)
class RegistrationResult:
    """What a successful registration stored.

    Deliberately not the embedding and not the image: the vector stays in the
    index, and what leaves this service is the user id plus the identity of the
    vector stored under it. The triple is what the row now records, so a client
    can tell that a re-registration is needed after a model or preprocessing
    change. ``preprocessing_version`` is the derived
    ``Config.recorded_preprocessing_version`` rather than the raw setting: it
    names the two knobs that move the encoding, so a client comparing it against
    the deployment's is comparing whole pipelines.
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
    the configured size limit and decoded to RGB — the engine's only colour
    order — by the shared decode in :mod:`imaging.decode`, which refuses anything
    whose size cannot be bounded before a raster is allocated and checks the
    pixel cap again on the decoder's answer. The decoded image goes to
    ``engine.detect``, and the one vector that comes back is validated and
    written through ``upsert_embedding``, which commits its own write. This flow
    returns only after that write has returned, so a returned
    :class:`RegistrationResult` means a durable row.

    Every failure raises a :class:`SignupError`; the upload is closed on the way
    out either way. ``settings`` is passed in rather than read from the module
    singleton so the caller — and a test — decides which limits apply.
    """
    try:
        data = await _read_within_limit(upload, settings)
        # Both of the calls below block, and neither yields: `cv2.imdecode` runs
        # a decoder and dlib runs a detector, both in C, on this thread until
        # they finish. Left on the event loop they would stop this process from
        # doing anything else — including answering ``/healthz`` and ``/ready``,
        # which the deployment probes with a ten-second timeout, so a large
        # photo could get the container restarted while it was being decoded,
        # mid-write. They run on a thread for the reason the consumer already
        # does the same work that way (``indexer/sqs.py``): a slow photo must not
        # stop the process from taking the next one.
        image = await asyncio.to_thread(_decode_rgb, data, settings)
        face = await asyncio.to_thread(_one_face, engine, image)
        embedding = _checked_embedding(face.embedding)
        await _store(session, user_id, embedding, settings)
    finally:
        await upload.close()

    logger.info("stored face embedding for user %s", user_id)
    return RegistrationResult(
        user_id=user_id,
        model_name=settings.face_model_name,
        model_version=settings.face_model_version,
        preprocessing_version=settings.recorded_preprocessing_version,
    )


async def _read_within_limit(upload: UploadFile, settings: Config) -> bytes:
    """The upload's bytes, except that reading stops one byte past the limit.

    The bound is what makes the size check a refusal rather than a measurement:
    an upload of several gigabytes is never pulled into memory to be told it is
    too big, and the single byte read past the limit is enough to know it is
    over. The number is ``Config.max_image_size_bytes`` — the same one the
    storage adapter is built with, since the worker reads image bytes too.
    """
    limit = settings.max_image_size_bytes
    data = await upload.read(limit + 1)
    if len(data) > limit:
        raise ImageTooLargeError(
            f"the uploaded image is over the {settings.max_image_size_mb} MB limit"
        )
    return data


def _decode_rgb(data: bytes, settings: Config) -> np.ndarray:
    """The upload decoded to ``HxWx3`` RGB — the shared decode, in this layer's words.

    The decode itself, and the order that makes the pixel cap a refusal rather
    than a measurement, live in :mod:`imaging.decode`, which the event-photo
    pipeline calls too: a file whose size cannot be established is refused there
    before any decoder allocates a raster, and the decode's answer is checked
    against the cap again because the header is attacker-controlled and the
    decode is not.

    What belongs here is the translation. The shared module speaks no code and
    no status — those are this layer's — so each of its failures becomes the
    signup failure the route maps to a response, with the upload's own wording.
    The pixel-cap messages are the shared module's, because they name the
    dimensions that made the refusal.
    """
    try:
        return decode_rgb(data, max_image_pixels=settings.max_image_pixels)
    except UndecodableImage as exc:
        raise UnreadableImageError("the uploaded file is not a decodable image") from exc
    except UnknownImageSize as exc:
        raise UnknownImageSizeError("the uploaded image's size could not be established") from exc
    except TooManyPixels as exc:
        raise ImageTooManyPixelsError(str(exc)) from exc
    except DecoderOutOfMemory as exc:
        raise DecoderOutOfMemoryError(
            "the uploaded image could not be decoded on this server"
        ) from exc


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
    it is handed — and everything the engine's own guard refuses is a vector the
    index must not hold either. A vector the column cannot hold, one that is not
    a number, or one with no direction must fail here, as a rejected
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
    # A vector with no direction must never reach the index: cosine distance
    # against one is undefined, and the row is stored all the same, so the
    # registration succeeds and the user's matching is quietly wrong from then
    # on. The engine refuses it at its own boundary for the same reason; this
    # flow cannot assume it was the engine's guard that ran.
    #
    # The check is on the value the column will hold, which is the float32 the
    # cast below produces — not on the float64 the numbers arrived as. Measured
    # against the deployment's pgvector (0.8.7): an all-1e-30 `vector(128)` sits
    # 0 away from all forty dlib-shaped unit vectors it was queried with — a
    # perfect match with every face in the index — and NaN away from itself.
    # Every element of it survives the cast as a non-zero float32, so
    # `not stored.any()` keeps it; what does not survive is the squares, which is
    # why the norm is the test, and why it has to be the norm *of the stored
    # value*: it is 0 exactly on that row, and 1.1e-21 at 1e-22, where the
    # distances come back right. That is the same rule
    # ``indexer.inference._checked_vector`` applies before it normalises.
    stored = vector.astype(np.float32)
    if float(np.linalg.norm(stored)) == 0.0:
        raise InvalidEmbeddingError("the engine returned a zero-norm embedding")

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

    The identity written is the same one ``indexer/matching.py`` queries with,
    both read from the settings: the triple's preprocessing version is the
    derived ``recorded_preprocessing_version``, so the detector and jitter
    settings that move the encoding move the recorded identity with them.
    """
    try:
        await upsert_embedding(
            session,
            user_id,
            embedding,
            model_name=settings.face_model_name,
            model_version=settings.face_model_version,
            preprocessing_version=settings.recorded_preprocessing_version,
        )
    except SQLAlchemyError as exc:
        raise PersistenceFailedError("the embedding could not be stored") from exc
