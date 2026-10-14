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
