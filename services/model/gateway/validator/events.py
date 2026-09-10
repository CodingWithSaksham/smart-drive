from pydantic import BaseModel, Field

MAX_IMAGES_PER_BATCH = 10_000


class EventImage(BaseModel):
    """A single image submitted for indexing."""

    image_id: str = Field(min_length=1, description="Stable image id from storage")
    image_url: str = Field(min_length=1, description="CDN / storage URL of the image")


class EventIndexRequest(BaseModel):
    """Body of POST /events/{event_id}/index."""

    images: list[EventImage] = Field(
        min_length=1,
        max_length=MAX_IMAGES_PER_BATCH,
        description=f"Images to index (1-{MAX_IMAGES_PER_BATCH:,})",
    )
