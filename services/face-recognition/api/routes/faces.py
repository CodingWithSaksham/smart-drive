"""``POST /faces/register``: the signup flow, reached over HTTP.

The route is thin on purpose. It takes the user id from the verified token
rather than from the request, hands the upload, the engine, a session and the
settings to :func:`api.signup.register_face`, and renders what comes back: a
201 naming the user and the vector now stored, or the status and
machine-readable code the failure maps to. It never reads the image, never
closes the upload and never touches the session's transaction — the flow owns
all three.

Failures are mapped by type, never by parsing a message: the class a
:class:`~api.exceptions.SignupError` is an instance of *is* the status it means.
"""

from __future__ import annotations

from typing import Annotated

# Runtime import on purpose: pydantic resolves the response model's annotations
# when the class is created, so this name in a type-checking block would leave
# `user_id` unresolved.
from uuid import UUID  # noqa: TC003

from fastapi import APIRouter, File, UploadFile, status
from fastapi.responses import JSONResponse
from pydantic import BaseModel, Field

# Imported at runtime on purpose: FastAPI resolves a route's annotations when it
# builds the app, so these aliases in a type-checking block would leave every
# parameter unresolved.
from api.deps import ConfigDep, CurrentUserIdDep, FaceEngineDep, SessionDep  # noqa: TC001
from api.exceptions import (
    ImageTooLargeError,
    ImageTooManyPixelsError,
    InferenceFailedError,
    InvalidEmbeddingError,
    MultipleFacesDetectedError,
    NoFaceDetectedError,
    PersistenceFailedError,
    SignupError,
    UnreadableImageError,
)
from api.signup import register_face
from config import config

router = APIRouter(prefix="/faces", tags=["faces"])


class RegistrationResponse(BaseModel):
    """What a successful registration stored — and nothing else.

    Deliberately not the photo, a crop of it or the embedding: the vector stays
    in the index, and what leaves this service is the user id plus the identity
    of what was stored under it, so a client can tell when a change to the model
    or the preprocessing means it should register again. There is no timestamp
    (ruling R39): the row has one, issue #4 asks for the identity and the user
    id, and nothing reads a registration time.
    """

    user_id: UUID = Field(description="The registered user, from the token's `sub` claim")
    model_name: str = Field(description="The face model that produced the stored embedding")
    model_version: str = Field(description="The version of that model")
    preprocessing_version: str = Field(
        description="The preprocessing the stored vector was produced under"
    )


class ErrorResponse(BaseModel):
    """A refusal: the code a client switches on, and the reason for a human."""

    code: str = Field(description="Machine-readable failure code, stable per failure type")
    detail: str = Field(description="Human-readable explanation, never image bytes or a vector")


# The status each failure type means. Keyed by the exact class, so a failure
# this route has not been taught is the catch-all's 500 rather than a guess at
# what it resembles. `inference_failed` is 503 and not a 4xx: the engine failing
# is a server-side condition the same request may well survive on a retry. The
# two face-count refusals are 422 because the image is valid and decodable — it
# simply does not hold exactly one face.
_STATUS_BY_ERROR: dict[type[SignupError], int] = {
    ImageTooLargeError: status.HTTP_413_CONTENT_TOO_LARGE,
    ImageTooManyPixelsError: status.HTTP_413_CONTENT_TOO_LARGE,
    UnreadableImageError: status.HTTP_400_BAD_REQUEST,
    NoFaceDetectedError: status.HTTP_422_UNPROCESSABLE_CONTENT,
    MultipleFacesDetectedError: status.HTTP_422_UNPROCESSABLE_CONTENT,
    InferenceFailedError: status.HTTP_503_SERVICE_UNAVAILABLE,
    InvalidEmbeddingError: status.HTTP_500_INTERNAL_SERVER_ERROR,
    PersistenceFailedError: status.HTTP_500_INTERNAL_SERVER_ERROR,
}

# Built from the process's configuration rather than written out, so the
# documented limits are the ones this deployment enforces.
_DESCRIPTION = f"""
Register the authenticated user's face from one uploaded photo.

Upload the photo as `multipart/form-data`, under a single file field named
`image`: a JPEG or a PNG is what a client should send, and any format this
service's decoder reads is accepted. The photo must hold exactly one face — none,
or more than one, is refused rather than guessed at. An upload is bounded by
`MAX_IMAGE_SIZE_MB` ({config.max_image_size_mb} MB) and by `MAX_IMAGE_PIXELS`
({config.max_image_pixels:,} pixels); one over either limit is refused before the
face engine is reached.

An `Authorization: Bearer <access token>` header is required. The user id comes
from the verified token's `sub` claim: this service never creates an Auth user,
and a `user_id` in the body or the query string is ignored. A refresh token is
refused, and so is a correctly signed token whose `sub` carries no user id this
service can write against.

A successful registration answers **201** with the user id and the identity of
the vector now stored: `user_id`, `model_name`, `model_version` and
`preprocessing_version`. The photo, a crop of it and the embedding are never
returned, for any status.

**A second registration for the same user replaces the stored embedding** —
exactly one row per user is ever kept, written with
`INSERT ... ON CONFLICT (user_id) DO UPDATE`. Re-registering is how a user
replaces a photo that did not work, so it is neither refused nor stored as a
second row.

Failures answer with a status and a body of `{{"code": ..., "detail": ...}}`:

* `400` `unreadable_image` — the upload is not an image this service can decode
* `401` — no token, an expired one, a refresh token, or one whose `sub` names no
  user this service can write against; refused by the auth gate, or by the
  identity it leaves behind, before the upload is looked at. Every 401 carries
  FastAPI's own `{{"detail": ...}}` body rather than the `code` above, because
  none of them is raised here
* `413` `image_too_large` / `image_too_many_pixels` — over the byte or pixel limit
* `422` `no_face_detected` / `multiple_faces_detected` — a decodable image that
  does not hold exactly one face. That status is also what the framework answers
  when the request carries no `image` field at all, under its own `detail` body
* `500` `invalid_embedding` / `persistence_failed` / `registration_failed` — the
  engine produced an unstorable vector, the write failed, or the failure has no
  status of its own
* `503` `inference_failed` — the face engine could not process the image
"""


@router.post(
    "/register",
    status_code=status.HTTP_201_CREATED,
    response_model=RegistrationResponse,
    summary="Register the authenticated user's face",
    description=_DESCRIPTION,
    responses={
        400: {"model": ErrorResponse, "description": "The upload is not a decodable image."},
        401: {
            "description": "No token, an expired or invalid one, a refresh token, or one whose "
            "`sub` names no user this service can write against — refused by the auth gate or "
            "by the identity it leaves behind, with FastAPI's `detail` body.",
        },
        413: {
            "model": ErrorResponse,
            "description": "The image is over the configured byte or pixel limit.",
        },
        422: {
            "model": ErrorResponse,
            "description": "The image holds no face, or more than one face. A request with no "
            "`image` field is refused by the framework under the same status and its own body.",
        },
        500: {
            "model": ErrorResponse,
            "description": "`invalid_embedding` — the engine produced a vector the index "
            "cannot hold; `persistence_failed` — the embedding could not be stored; or "
            "`registration_failed` — a failure with no status of its own.",
        },
        503: {
            "model": ErrorResponse,
            "description": "The face engine could not process the image; the request is "
            "worth retrying.",
        },
    },
)
async def register(
    image: Annotated[UploadFile, File(description="The photo to register: one face, JPEG or PNG.")],
    user_id: CurrentUserIdDep,
    engine: FaceEngineDep,
    session: SessionDep,
    settings: ConfigDep,
) -> RegistrationResponse | JSONResponse:
    """Register the token's user from ``image``, or answer with the reason it was refused.

    The upload is closed by the flow, whatever happened, so nothing here
    releases it: a second close is exactly the kind of lifecycle bug a spooled
    temporary file makes visible. The flow also commits its own write, so a
    returned result means a durable row and the 201 below is a statement about
    one.
    """
    try:
        registration = await register_face(
            image,
            user_id=user_id,
            engine=engine,
            session=session,
            settings=settings,
        )
    except SignupError as exc:
        return _error_response(exc)

    return RegistrationResponse(
        user_id=registration.user_id,
        model_name=registration.model_name,
        model_version=registration.model_version,
        preprocessing_version=registration.preprocessing_version,
    )


def _error_response(exc: SignupError) -> JSONResponse:
    """The failure as its own status and its own code, never as a success body."""
    return JSONResponse(
        status_code=_STATUS_BY_ERROR.get(type(exc), status.HTTP_500_INTERNAL_SERVER_ERROR),
        content=ErrorResponse(code=exc.code, detail=str(exc)).model_dump(),
    )
