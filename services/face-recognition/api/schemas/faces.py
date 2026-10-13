"""The bodies ``/faces`` answers with.

What leaves the service: the user id and the identity of the vector stored under
it, or the code and the reason a registration was refused. The route's only input
is an upload, so there is no request body to describe here.

Nothing in this module carries the photo, a crop of it or the embedding.
"""

# Runtime import on purpose: pydantic resolves a model's annotations when the
# class is created, so this name in a type-checking block would leave `user_id`
# unresolved.
from uuid import UUID

from pydantic import BaseModel, Field


class RegistrationResponse(BaseModel):
    """What a successful registration stored — and nothing else.

    Deliberately not the photo, a crop of it or the embedding: the vector stays
    in the index, and what leaves this service is the user id plus the identity
    of what was stored under it, so a client can tell when a change to the model
    or the preprocessing means it should register again. There is no timestamp:
    the row has one, issue #4 asks for the identity and the user id, and nothing
    reads a registration time.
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
