from typing import ClassVar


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
