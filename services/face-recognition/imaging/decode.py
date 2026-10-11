"""The decode both callers share: an object's bytes to one bounded RGB raster.

Two layers need to turn bytes into the array the face engine takes — the signup
upload and the event-photo pipeline — and neither may import the other. This
module is that shared step and nothing else: no HTTP status, no retry policy, no
settings object. It raises its own failures, and each caller maps them into the
vocabulary its layer speaks.

The order is the point. ``cv2.imdecode`` allocates a raster the size of the
image it decodes, so a file whose size cannot be established first is a file
whose memory cost cannot be bounded, and a few-hundred-KB file can expand to
gigabytes. ``PIL.Image.open`` parses the header and stops, so it answers the
declared size without allocating anything — and a file it cannot identify is
**refused**, not passed down to cv2, because passing it down is exactly the case
where the cap never answers: an OpenCV-only format would decode to a full raster
nobody had bounded. The decoded shape is checked again afterwards, because the
header is attacker-controlled and the decoder's answer is not.

The conversion is unconditional and lives here for the reason the engine
refuses to guess it: ``imdecode`` hands back BGR, the engine takes RGB, and the
two cannot be told apart by inspection, so a guess would change the embedding
without saying so.
"""

from __future__ import annotations

import io

import cv2
import numpy as np
from PIL import Image, UnidentifiedImageError


class DecodeError(Exception):
    """Base of the three failures this module raises.

    No ``code`` and no ``permanent``: those are each caller's vocabulary — the
    API maps these to HTTP statuses, the indexer maps them to the
    permanent/transient split its queue consumer acts on — so the translation
    belongs at the call site, where the word means something.
    """


class UndecodableImage(DecodeError):  # noqa: N818 — the family is named for the failure
    """The bytes are not an image this decoder can read.

    The size was established and the data does not decode: truncated, corrupt,
    or in a format the decoder has no codec for.
    """


class TooManyPixels(DecodeError):  # noqa: N818 — the family is named for the failure
    """The image is over ``max_image_pixels`` — as declared, or as decoded."""


class UnknownImageSize(DecodeError):  # noqa: N818 — the family is named for the failure
    """The image's size could not be established, so it cannot be bounded.

    Pillow could not read the header, and that is a refusal rather than a
    pass-through: the bytes may well be a valid image in a format Pillow does
    not read — Radiance HDR is one cv2 decodes and Pillow cannot identify — and
    handing it to a decoder that allocates the whole raster on the strength of a
    header nobody read is how an unbounded bitmap gets built. It is *not* this
    module's "not an image" failure: the file may decode perfectly well; what
    cannot be done is proving the raster is within the limit before it exists.
    """


# ponytail: this code was duplicated in api/signup.py and indexer/pipeline.py,
# each copy carrying a note to extract it "when a third decoder appears, or the
# first time one of the two guards changes without the other". The second clause
# fired: a file Pillow cannot identify is now refused in both. The ceiling that
# note named is spent rather than deferred — what would re-open the question is
# a caller that needs a different order of checks, and there is none.
def decode_rgb(data: bytes, *, max_image_pixels: int) -> np.ndarray:
    """``data`` decoded to ``HxWx3`` RGB, or refused before a raster is allocated.

    Raises :class:`UnknownImageSize` when the declared size cannot be
    established, :class:`TooManyPixels` when that size — or the decoded raster —
    is over ``max_image_pixels``, and :class:`UndecodableImage` when the bytes
    do not decode.
    """
    _check_declared_pixels(data, max_image_pixels)

    try:
        decoded = cv2.imdecode(np.frombuffer(data, dtype=np.uint8), cv2.IMREAD_COLOR)
    except cv2.error as exc:
        raise UndecodableImage("the image could not be decoded") from exc

    if decoded is None:
        raise UndecodableImage("the image could not be decoded")

    height, width = decoded.shape[:2]
    if height * width > max_image_pixels:
        raise TooManyPixels(
            f"the image is {width}x{height} pixels, over the {max_image_pixels} limit"
        )

    return cv2.cvtColor(decoded, cv2.COLOR_BGR2RGB)


def _check_declared_pixels(data: bytes, max_image_pixels: int) -> None:
    """Refuse an image whose size cannot be established, or is already too big.

    ``PIL.Image.open`` parses the header and stops: it answers the declared size
    without allocating the raster, which is what makes the cap a refusal rather
    than a measurement. Every way that parse can fail is a refusal of its own —
    a file Pillow will not identify has no size this module can check, and
    leaving it to cv2 is the one path where the cap never answers at all.
    """
    try:
        with Image.open(io.BytesIO(data)) as image:
            width, height = image.size
    except Image.DecompressionBombError as exc:
        raise TooManyPixels(
            f"the image declares more pixels than the {max_image_pixels} limit"
        ) from exc
    except (UnidentifiedImageError, OSError, ValueError) as exc:
        raise UnknownImageSize(
            "the image's size could not be established, so it cannot be bounded before decoding"
        ) from exc

    if width * height > max_image_pixels:
        raise TooManyPixels(
            f"the image declares {width}x{height} pixels, over the {max_image_pixels} limit"
        )
