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

One decode failure is not about the bytes at all. When the decoder cannot
*allocate* the raster, that is a condition about the machine: the same photo may
decode on a worker that is not already holding several rasters of its own,
which is why it is :class:`DecoderOutOfMemory` and not
:class:`UndecodableImage`. Marking it permanently bad would discard a user's
photo on evidence about the machine; as a retryable failure, a retry that
genuinely cannot succeed exhausts the caller's redrive policy and lands where a
person sees it.
"""

from __future__ import annotations

import io

import cv2
import numpy as np
from PIL import Image, UnidentifiedImageError

# The statuses OpenCV reports for an allocation it could not satisfy.
# ``StsNoMem`` is measured on the path that matters: a 7000x7000 PNG decoded with
# the process's address space held just above what it already used raises
# ``cv2.error`` with ``code == -4`` and ``err == "Failed to allocate 147000000
# bytes"``. Of the 29 ``cv2.Error.Sts*`` constants it is the only one that means
# "this machine could not give the decoder memory": ``StsBadMemBlock`` (-214) is
# an internal invariant about a block that no retry changes, and ``StsNullPtr``
# (-27) is a caller bug. Every ``cv2.error`` carries ``code``, so the ``getattr``
# default never fires; it is belt-and-braces around a handler. What classifies is
# the comparison — ``None``, which is what an error carrying no status holds,
# falls to the "undecodable" side rather than matching a memory status by
# accident.
_OUT_OF_MEMORY_STATUSES = frozenset({cv2.Error.StsNoMem})


class DecodeError(Exception):
    """Base of the four failures this module raises.

    No ``code`` and no ``permanent``: those are each caller's vocabulary — the
    API maps these to HTTP statuses, the indexer maps them to the
    permanent/transient split its queue consumer acts on — so the translation
    belongs at the call site, where the word means something. That holds for
    :class:`DecoderOutOfMemory` too, whose polarity is the opposite of the other
    three and is the callers' to state.
    """


class UndecodableImage(DecodeError):  # noqa: N818 — the family is named for the failure
    """The bytes are not a usable image.

    Two paths reach it. The header parser identified the format and refused to
    state a size — a JPEG cut in half reports "Truncated File Read" — or the
    size was stated and the decoder refused the data. Either way this service
    will not read the upload, which is what separates it from
    :class:`UnknownImageSize`: both refuse, but this one refuses a file whose
    format was recognised.

    The parser's refusal is evidence, not proof. Over 2,134 truncation cut
    points in six formats cv2 decoded none of them, so for that population the
    two agree — but a file whose header declares a shape the parser does not
    support, a BMP with a ``biSize`` outside its whitelist, is refused here
    while cv2 renders it correctly. Which decoder could have read the upload is
    not what the client acts on; that this one would not is.
    """


class TooManyPixels(DecodeError):  # noqa: N818 — the family is named for the failure
    """The image is over ``max_image_pixels`` — as declared, or as decoded."""


class UnknownImageSize(DecodeError):  # noqa: N818 — the family is named for the failure
    """The format was not identified, so no size was established and none can be bounded.

    Pillow did not recognise the file, and refusing rather than passing it down
    is the point: the bytes may well be a valid image in a format Pillow does not
    read — Radiance HDR is one cv2 decodes and Pillow cannot identify — and
    handing that to a decoder which allocates the whole raster on the strength of
    a header nobody read is how an unbounded bitmap gets built. It is *not* this
    module's "not an image" failure either: nothing here established that the
    file is bad, only that the raster could not be proven to be within the limit
    before it existed.
    """


class DecoderOutOfMemory(DecodeError):  # noqa: N818 — the family is named for the failure
    """The decoder could not allocate the raster it was about to build.

    A condition about the machine rather than about the bytes: the same photo may
    decode on a worker that is not already holding several rasters. It is
    therefore the one decode failure whose callers may treat it as worth another
    attempt, and it is the only one this module raises that says nothing about
    the file.
    """


# ponytail: this code was duplicated in api/signup.py and indexer/pipeline.py,
# each copy carrying a note to extract it "when a third decoder appears, or the
# first time one of the two guards changes without the other". Neither clause
# fired on its own — no third decoder of this kind appeared, and the one guard
# that did change was changed in both copies at once. The extraction is a ruling
# rather than a trigger: the alternative was making the same refusal twice, by
# hand, in two layers. What would re-open the question is a caller that needs a
# different order of checks, and there is none.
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
        if getattr(exc, "code", None) in _OUT_OF_MEMORY_STATUSES:
            raise DecoderOutOfMemory("the decoder could not allocate the image") from exc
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
    leaving it to cv2 is the one path where the cap never answers at all — and
    the refusal is typed by what the parser's failure said about the file rather
    than by which clause caught it.

    ``UnidentifiedImageError`` is a subclass of ``OSError``, so its clause has to
    come first: an unrecognised format is the one failure of the four that leaves
    the file's own validity unproven, and it would otherwise be classified as
    broken by the broader clause below it.
    """
    try:
        with Image.open(io.BytesIO(data)) as image:
            width, height = image.size
    except Image.DecompressionBombError as exc:
        raise TooManyPixels(
            f"the image declares more pixels than the {max_image_pixels} limit"
        ) from exc
    except (UnidentifiedImageError, ValueError) as exc:
        raise UnknownImageSize(
            "the image's format was not identified, so its size could not be established"
        ) from exc
    except OSError as exc:
        # What a plugin raises once it has engaged with the format: the stream
        # is cut short, or the variant is outside what the plugin supports. No
        # size was stated either way, so nothing bounds the decode — which is
        # the refusal this clause is for. The second shape is the parser's
        # boundary rather than the file's fault, so the class docstring states
        # the population it was measured over instead of claiming brokenness.
        raise UndecodableImage("the image could not be decoded") from exc

    if width * height > max_image_pixels:
        raise TooManyPixels(
            f"the image declares {width}x{height} pixels, over the {max_image_pixels} limit"
        )
