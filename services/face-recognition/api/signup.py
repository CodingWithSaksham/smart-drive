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

**A registration also asks for the user's retroactive scan**, and that is the
one thing this flow does about photographs that were taken before it ran: once
the vector is committed, :class:`ScanRequester` is asked for the user, and the
worker that reads the request matches it against the event faces already stored.
The request is not part of the registration's answer — a send that fails, or one
that is never answered at all, is logged and swallowed, because the user is
registered either way and a queue outage is neither a reason to tell them their
photo was refused nor a reason to keep them waiting for the answer.

The upload is closed here, whatever happened: this module is the only thing that
reads it, so it is the thing that releases it.
"""

from __future__ import annotations

import asyncio
import logging
from dataclasses import dataclass
from typing import TYPE_CHECKING, Protocol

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
from indexer.inference import EMBEDDING_DIM, InferenceError, InvalidVectorError, check_index_vector

if TYPE_CHECKING:
    from typing import Any
    from uuid import UUID

    import numpy as np
    from sqlalchemy.ext.asyncio import AsyncSession
    from starlette.datastructures import UploadFile

    from config import Config
    from indexer.inference import DetectedFace, InferenceEngine

logger = logging.getLogger(__name__)

# What one registration may spend asking for its scan, whatever the requester
# does with the call. See :func:`_request_scan` for why it exists and why it is
# this number rather than a setting.
_SCAN_REQUEST_TIMEOUT_SECONDS = 5.0


class ScanRequester(Protocol):
    """The one thing this flow needs from the queue: ask for one user's scan.

    A callable taking the user id, and the narrowest form of one — the flow does
    not build the message, choose the queue or hold a client, so a test hands in
    a stub and the application hands in the process's send-only requester
    (``main.SqsScanRequester``, wired through ``api/deps``). ``indexer/results``
    declares ``Publisher`` the same way and for the same reason: the module that
    needs something of a queue states exactly what it needs, and neither side
    gains a registry or a factory to choose between.

    It is the user id rather than a serialised body because the flow knows the
    user and nothing else about the message: the type, the version and the moment
    are the sender's, and a flow that assembled them could put anything into
    them. A failure to send propagates — deciding what it means is the caller's,
    and this flow's answer is that a registration stands without its scan.
    """

    async def __call__(self, user_id: UUID) -> None:
        """Ask for ``user_id``'s retroactive scan, or raise."""
        ...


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
    scan_requester: ScanRequester,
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

    **The registration asks for its retroactive scan, and the answer does not
    wait on it.** Once the vector is committed — so the worker that reads the
    request finds a row rather than a race — ``scan_requester`` is asked for this
    user's scan, and that is the whole of what this flow does about the
    photographs taken before the registration: the message goes on the job queue
    and the worker does the rest. A failure to send is logged and swallowed
    (:func:`_request_scan`), because the user is registered either way — a missed
    scan is a missed scan, not a failed registration, and the alternative is a
    user told their photo was rejected when it was stored.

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
    await _request_scan(scan_requester, user_id)
    return RegistrationResult(user_id=user_id, **settings.identity)


async def _request_scan(scan_requester: ScanRequester, user_id: UUID) -> None:
    """Ask the worker for ``user_id``'s retroactive scan, and never fail over it.

    The vector is committed by the time this runs, so the registration is a fact
    whatever the queue does next. A send that fails is therefore not a
    registration that failed: the answer is already the user's, and turning a
    queue outage into a 500 would tell them their photo was refused when it was
    stored — a second attempt that has no better chance against the same outage.
    So the failure is a record and nothing else, and the response stays a 201.

    **A send that is never answered is the same decision applied to latency, and
    the failure clause alone does not make it.** A client carrying botocore's own
    defaults waits a minute to connect, a minute to read, and retries on top of
    both — so an endpoint that accepts the connection and then says nothing holds
    this call for minutes without raising anything for the clause below to
    swallow. The bound therefore belongs to this flow rather than to the queue
    client, because the flow is what has a user waiting on it: whatever the
    requester does with the call, the registration spends at most
    ``_SCAN_REQUEST_TIMEOUT_SECONDS`` on it. Five seconds is one attempt of the
    client the deployment wires in — ``sqs_client`` bounds a connect at two
    seconds and a read at three — so the flow waits out a send that is still in
    progress and never a retry, and it is under a twentieth of the 120 seconds a
    worker gives one job. It is not a setting: no deployment's answer here is a
    different order of magnitude, and the number decides nothing about who
    matches whom. The timeout arrives in the clause below as ``TimeoutError``, so
    it is recorded and answered like any other failure of the send.

    **The record carries the failure's type and never its text.** A queue
    client's failure renders the request it failed — the endpoint, and for a
    signing failure the credential scope with it — so what an operator gets is
    which failure this was, beside the user it was for, and the message the
    worker never received. Losing a scan is the outcome this whole clause
    accepts; leaking a credential while losing it is not.

    Nothing counts this failure. The failures counter is the *consumer's* — its
    categories name what the worker classified a job's failure as, and the
    vocabulary is a closed set with no code for a registration that could not
    reach the queue — so a code from here would either be a job's failure
    relabelled or the ``other`` bucket, and both would make the series claim
    more than it means. What says "this happened" is the record above.
    """
    try:
        async with asyncio.timeout(_SCAN_REQUEST_TIMEOUT_SECONDS):
            await scan_requester(user_id)
    except Exception as exc:
        logger.warning(
            "The retroactive scan could not be requested (user_id=%s, type=%s): "
            "the registration stands without it",
            user_id,
            type(exc).__name__,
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

    The rule is :func:`~indexer.inference.check_index_vector`'s — written down
    once, with the measurement behind its norm clause — and what this flow owns
    is the mapping: that refusal becomes :class:`InvalidEmbeddingError`, whose
    ``code`` the route turns into a response.
    """
    try:
        return check_index_vector(embedding, dim=EMBEDDING_DIM)
    except InvalidVectorError as exc:
        raise InvalidEmbeddingError(str(exc)) from exc


async def _store(
    session: AsyncSession, user_id: UUID, embedding: np.ndarray, settings: Config
) -> None:
    """Write the vector, and return only once the repository has committed it.

    ``upsert_embedding`` owns its commit (ruling R26) and replaces the user's
    previous row in the same statement, so a second registration is a
    replacement rather than a duplicate. Nothing is wrapped around it: an outer
    transaction would turn the returned success into a promise about a commit
    that has not happened yet.

    The identity written is the same one ``indexer/matching.py`` queries with —
    both pass ``Config.identity``, the one place the three fields are composed —
    so the detector and jitter settings that move the encoding move the recorded
    identity with them.
    """
    try:
        await upsert_embedding(session, user_id, embedding, **settings.identity)
    except SQLAlchemyError as exc:
        raise PersistenceFailedError("the embedding could not be stored") from exc
