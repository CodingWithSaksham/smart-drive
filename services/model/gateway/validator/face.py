"""
Validated face-registration upload.

The multipart form is a model and content checks are a
model_validator. This works because Starlette's multipart parser has
already spooled the file part and rewound it to position 0 before
validation runs — so the empty / size checks are a synchronous seek/tell,
no async read needed. Oversized uploads therefore surface as a uniform
422 like every other validation failure (no 413).
"""

from __future__ import annotations

from os import SEEK_END
from typing import Annotated, Self

from fastapi import Form, UploadFile
from pydantic import BaseModel, Field, model_validator

from shared.config import cfg


class FaceUpload(BaseModel):
    """Multipart form for face registration: user id + profile photo."""

    user_id: str = Field(min_length=1, description="User id this photo belongs to")
    photo: UploadFile

    @model_validator(mode="after")
    def _photo_within_limits(self) -> Self:
        """Reject empty or oversized uploads (file is already spooled)."""
        size = self.photo.file.seek(0, SEEK_END)
        self.photo.file.seek(0)
        if size == 0:
            raise ValueError("Empty image file")
        if size > cfg.max_image_size_mb * 1024 * 1024:
            raise ValueError(f"Image too large (max {cfg.max_image_size_mb}MB)")
        return self


FaceRegistration = Annotated[FaceUpload, Form()]
