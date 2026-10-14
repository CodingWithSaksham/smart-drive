from typing import ClassVar


class SignupError(Exception):
    """Base of every failure this flow reports.

    ``code`` is the stable, machine-readable name the route maps to a response;
    the message is for a human and is never parsed. Neither ever carries image
    bytes, a crop or a vector.

    The failures are typed rather than one class with a code argument so a
    caller may catch a family — "the request was bad" — without matching on
    strings, while a caller that wants the exact reason reads ``code``.
    """

    code: ClassVar[str] = "registration_failed"


class ImageTooLargeError(SignupError):
    """The upload is over the configured byte limit and was not read past it."""

    code = "image_too_large"


class ImageTooManyPixelsError(SignupError):
    """The decoded image is over the configured pixel cap.

    The cap exists so a small compressed file cannot expand into an unbounded
    bitmap.
    """

    code = "image_too_many_pixels"


class UnreadableImageError(SignupError):
    """The bytes are not a usable image.

    The header parser identified the format and refused to state a size — a cut
    JPEG, or a variant it does not support — or the size was established and the
    decoder refused the data. Either way this service will not read the upload,
    which is what the client acts on: the file has to change. Which decoder
    might have read it is not a claim this is making.
    """

    code = "unreadable_image"


class UnknownImageSizeError(SignupError):
    """The upload's format was not identified, so its pixels cannot be bounded.

    Deliberately not ``UnreadableImageError``: the file may be a decodable image
    in a format the header parser does not read, and telling the client it is
    undecodable would be a claim this service cannot make. What it can say is
    that a decoder would allocate a raster nothing had bounded first, which is
    why the upload was refused without being decoded.
    """

    code = "unknown_image_size"


class NoFaceDetectedError(SignupError):
    """The image holds no detectable face, so there is nothing to register."""

    code = "no_face_detected"


class MultipleFacesDetectedError(SignupError):
    """The image holds more than one face, so no one of them is the user."""

    code = "multiple_faces_detected"


class InvalidEmbeddingError(SignupError):
    """The engine returned a vector the index cannot hold."""

    code = "invalid_embedding"


class InferenceFailedError(SignupError):
    """The engine itself failed, as distinct from finding no face.

    A server-side failure rather than a bad photo: the upload may well be fine
    and the model unavailable, which is a different response from a rejection.
    """

    code = "inference_failed"


class DecoderOutOfMemoryError(SignupError):
    """The decoder could not allocate the upload's raster.

    The one decode failure that is the server's rather than the upload's: the
    photo may be perfectly good and the machine too loaded to hold one more
    bitmap, so the client is told to come back rather than that its file is bad —
    and a retry on a less-loaded server may well succeed. It answers under a code
    of its own so that telling "your file is broken" apart from "we were full"
    does not depend on reading a message.
    """

    code = "decoder_out_of_memory"


class PersistenceFailedError(SignupError):
    """The embedding could not be stored, so no registration happened."""

    code = "persistence_failed"
