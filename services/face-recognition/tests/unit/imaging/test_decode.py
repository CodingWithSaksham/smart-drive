"""Unit tests for the shared decode in ``imaging/decode``.

The module answers one question before a decoder runs — how big is this image —
and refuses the file when it cannot. That refusal is why it exists:
``cv2.imdecode`` allocates the whole raster before returning it, so a file whose
size cannot be established first is one whose memory cost cannot be bounded, and
a few-hundred-KB file can expand to gigabytes.

Two callers share it, the signup upload and the event-photo pipeline, and
neither's failure vocabulary is here. This module raises its own types; each
caller maps them to the codes and statuses its own layer speaks.
"""

from __future__ import annotations

import contextlib
import io
from typing import TYPE_CHECKING, Any

import cv2
import numpy as np
import pytest
from PIL import Image, UnidentifiedImageError

from imaging.decode import decode_rgb
from imaging.exceptions import (
    DecodeError,
    DecoderOutOfMemory,
    TooManyPixels,
    UndecodableImage,
    UnknownImageSize,
)

if TYPE_CHECKING:
    from collections.abc import Generator

pytestmark = pytest.mark.unit

_SIDE = 16  # the fixture image is 16x16, so 256 pixels
_CAP = 1_000_000


# ── Fixtures ──────────────────────────────────────────────────────────────────


def _rgb(*, red: int = 200, green: int = 20, blue: int = 30, size: int = _SIDE) -> np.ndarray:
    """A solid ``HxWx3`` RGB image whose three channels all differ.

    Differing values are the point: equal channels look the same after a BGR
    swap, so the colour-order test would pass whatever the decode did.
    """
    image = np.zeros((size, size, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = red, green, blue
    return image


def _png_bytes(image: np.ndarray) -> bytes:
    """``image`` (RGB) as PNG bytes.

    ``imencode`` writes BGR like every other cv2 encoder, so converting first is
    what makes the decode-and-convert round trip return exactly ``image``. PNG
    because it is lossless: the channel assertions compare exact values.
    """
    encoded, buffer = cv2.imencode(".png", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _rgba_png_bytes(image: np.ndarray) -> bytes:
    """``image`` (RGB) as a four-channel PNG, the way a phone photo often is."""
    rgba = np.dstack([image, np.full(image.shape[:2], 255, dtype=np.uint8)])
    buffer = io.BytesIO()
    Image.fromarray(rgba, mode="RGBA").save(buffer, format="PNG")
    return buffer.getvalue()


def _hdr_bytes(image: np.ndarray) -> bytes:
    """``image`` as Radiance HDR — a format Pillow cannot identify.

    cv2 both writes and reads ``.hdr``; Pillow has no reader for it. That is the
    shape of the hole the size check exists to close: a file OpenCV will happily
    decode to a full raster, whose size no other parser can establish first.
    """
    encoded, buffer = cv2.imencode(".hdr", image.astype(np.float32) / 255.0)
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


def _half_png_bytes() -> bytes:
    """A PNG truncated inside its data stream: the header parses, the image does not.

    Pillow reads the header and stops, so it answers this file's size; cv2 has
    to read the data it is missing and refuses it.
    """
    data = _png_bytes(_rgb())
    return data[: len(data) // 2]


def _half_jpeg_bytes() -> bytes:
    """A JPEG cut inside its data stream, where Pillow's *parse* is what refuses it.

    The JPEG plugin reads past the marker it identifies the format by, so a cut
    file raises ``OSError`` ("Truncated File Read") from ``Image.open`` itself
    rather than opening — which is the clause that would otherwise go untested.
    Measured over 59 cut points across six formats: every file Pillow refused
    this way was refused by cv2 as well.
    """
    image = np.zeros((64, 64, 3), dtype=np.uint8)
    image[:, :, 0], image[:, :, 1], image[:, :, 2] = 200, 20, 30
    encoded, buffer = cv2.imencode(".jpg", cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert encoded, "the fixture image must encode"
    data = buffer.tobytes()
    return data[: len(data) // 2]


def _vmsize_bytes() -> int | None:
    """This process's address space, as ``VmSize``, or ``None`` where there is no procfs."""
    try:
        with open("/proc/self/status") as status:
            for line in status:
                if line.startswith("VmSize:"):
                    return int(line.split()[1]) * 1024
    except OSError:
        return None
    return None


@contextlib.contextmanager
def _capped_address_space(headroom: int = 32 * 1024 * 1024) -> Generator[None]:
    """Hold this process a little above the address space it already uses.

    The window is one decode: the raster below needs ~147 MB and cannot be
    allocated, while the headroom left over covers the header parse, the failure
    and its traceback. The soft limit is restored on the way out and the hard
    limit is never touched, so the cap cannot outlive the test.
    """
    resource = pytest.importorskip("resource")  # POSIX only
    current = _vmsize_bytes()
    if current is None:
        pytest.skip("capping the address space needs /proc/self/status")

    soft, hard = resource.getrlimit(resource.RLIMIT_AS)
    resource.setrlimit(resource.RLIMIT_AS, (current + headroom, hard))
    try:
        yield
    finally:
        resource.setrlimit(resource.RLIMIT_AS, (soft, hard))


@pytest.fixture(scope="module")
def wide_png() -> bytes:
    """A 7000x7000 PNG — 49 Mpx, inside the shipped 50M cap, ~147 MB decoded.

    Solid colour, so it compresses to roughly 150 KB and costs nothing to send:
    what is large is the raster, not the file, which is the whole reason the
    pixel cap exists. Built before any test caps the address space.
    """
    encoded, buffer = cv2.imencode(".png", np.zeros((7000, 7000, 3), dtype=np.uint8))
    assert encoded, "the fixture image must encode"
    return buffer.tobytes()


@pytest.fixture
def decode_spy(monkeypatch: pytest.MonkeyPatch) -> list[int]:
    """Every ``cv2.imdecode`` call, recorded — the ordering assertions read this."""
    calls: list[int] = []
    real_imdecode = cv2.imdecode

    def spy(buffer: np.ndarray, *args: Any, **kwargs: Any) -> Any:
        calls.append(buffer.size)
        return real_imdecode(buffer, *args, **kwargs)

    monkeypatch.setattr(cv2, "imdecode", spy)
    return calls


# ── The failure vocabulary ────────────────────────────────────────────────────


def test_every_failure_is_a_decode_error_and_carries_no_code() -> None:
    """The types are this module's; the codes belong to the layers that map them.

    The API turns these into HTTP statuses and the indexer turns them into the
    permanent/transient split the queue consumer acts on. A ``code`` or a
    ``permanent`` flag here would be a third vocabulary neither caller records —
    including for the one failure whose polarity is the opposite of the rest:
    that is the callers' to say, in their own words.
    """
    for error in (UndecodableImage, TooManyPixels, UnknownImageSize, DecoderOutOfMemory):
        assert issubclass(error, DecodeError)
        assert not hasattr(error, "code")
        assert not hasattr(error, "permanent")


# ── The size is established before anything is decoded ────────────────────────


def test_bytes_pillow_cannot_identify_are_refused_without_being_decoded(
    decode_spy: list[int],
) -> None:
    """A file Pillow cannot identify is refused, not passed down to cv2.

    cv2 decodes this one happily — that is the hole. Passing it through would
    mean the pixel cap never answered, the raster was allocated, and only the
    post-decode check could refuse, which is the ordering the cap exists to
    avoid: the bitmap is already in memory by then.
    """
    data = _hdr_bytes(_rgb())
    assert cv2.imdecode(np.frombuffer(data, np.uint8), cv2.IMREAD_COLOR) is not None
    decode_spy.clear()

    with pytest.raises(UnknownImageSize):
        decode_rgb(data, max_image_pixels=_CAP)

    assert decode_spy == []


def test_a_header_that_declares_more_pixels_than_the_cap_is_refused_before_the_decoder_runs(
    decode_spy: list[int],
) -> None:
    with pytest.raises(TooManyPixels):
        decode_rgb(_png_bytes(_rgb()), max_image_pixels=100)

    assert decode_spy == []


def test_a_decompression_bomb_header_is_refused(
    monkeypatch: pytest.MonkeyPatch, decode_spy: list[int]
) -> None:
    """Pillow raises instead of answering a size it considers a bomb.

    Reachable without a real bomb by lowering ``Image.MAX_IMAGE_PIXELS``: the
    refusal is Pillow's, and it is this module's too-many-pixels failure rather
    than a format it cannot identify — the file has a size, and it is too large.
    """
    monkeypatch.setattr(Image, "MAX_IMAGE_PIXELS", 4)  # the 16x16 fixture is 256 pixels

    with pytest.raises(TooManyPixels):
        decode_rgb(_png_bytes(_rgb()), max_image_pixels=_CAP)

    assert decode_spy == []


def test_an_image_at_the_pixel_cap_is_not_refused() -> None:
    """The cap is a bound, not a threshold: exactly at it is allowed through.

    Both sides are asserted because a ``>=`` slip would refuse an image at
    exactly the configured size, and only the at-the-cap half notices.
    """
    data = _png_bytes(_rgb())  # 16 x 16 = 256 pixels

    assert decode_rgb(data, max_image_pixels=256).shape == (_SIDE, _SIDE, 3)
    with pytest.raises(TooManyPixels):
        decode_rgb(data, max_image_pixels=255)


def test_the_decoded_size_is_checked_again_after_the_decode(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The header is attacker-controlled; the decoder's answer is not.

    A header that declares 16x16 while the decoder produces a larger raster is
    exactly what the second check is for, so the decoder is replaced with one
    that does that.
    """
    monkeypatch.setattr(
        cv2, "imdecode", lambda *args, **kwargs: np.zeros((400, 400, 3), dtype=np.uint8)
    )

    with pytest.raises(TooManyPixels):
        decode_rgb(_png_bytes(_rgb()), max_image_pixels=100_000)  # decoded: 160_000


# ── The decode ────────────────────────────────────────────────────────────────


def test_a_body_the_decoder_cannot_read_is_undecodable() -> None:
    """The header parsed, so the size was established — the data does not decode."""
    with pytest.raises(UndecodableImage):
        decode_rgb(_half_png_bytes(), max_image_pixels=_CAP)


def test_a_file_the_header_parser_finds_broken_is_undecodable(decode_spy: list[int]) -> None:
    """A parse that names the file broken is the file's failure, not the cap's.

    Pillow engaged the JPEG handler and found the stream cut short, which is
    evidence about the bytes rather than about what could not be measured — the
    distinction ``UnknownImageSize`` exists for. Refused here rather than handed
    to cv2 either way, so the ordering does not depend on which failure this is.
    """
    data = _half_jpeg_bytes()
    with pytest.raises(OSError) as caught:
        Image.open(io.BytesIO(data))
    # The fixture must exercise *this* clause: an unidentified format raises a
    # subclass of OSError and belongs to the other failure.
    assert not isinstance(caught.value, UnidentifiedImageError)
    decode_spy.clear()

    with pytest.raises(UndecodableImage):
        decode_rgb(data, max_image_pixels=_CAP)

    assert decode_spy == []


def test_a_decoder_that_cannot_allocate_is_its_own_failure(wide_png: bytes) -> None:
    """The library's real allocation failure, not a constructed exception.

    A machine that cannot give the decoder the raster says nothing about the
    bytes: the same file may decode on a worker that is not already holding
    several of them, so classifying it as undecodable would discard a photo on
    evidence about the machine. The status is cv2's own — measured on this path
    as ``code == -4`` with ``err == "Failed to allocate 147000000 bytes"``.
    """
    with _capped_address_space(), pytest.raises(DecoderOutOfMemory) as caught:
        decode_rgb(wide_png, max_image_pixels=50_000_000)

    cause = caught.value.__cause__
    assert isinstance(cause, cv2.error)
    assert cause.code == cv2.Error.StsNoMem


def test_a_decoder_that_raises_is_undecodable(monkeypatch: pytest.MonkeyPatch) -> None:
    """``imdecode`` raising is a refusal of the bytes, not an untyped escape.

    It raises rather than answering ``None`` for an empty buffer, so the library
    has both failure modes; a decoder failure that escaped here would reach a
    consumer as an unclassifiable cv2 error.
    """

    def exploding(*args: Any, **kwargs: Any) -> Any:
        error = cv2.error("the decoder refused the stream")
        # Stated rather than inherited: a constructed ``cv2.error`` takes
        # whatever the last real one left in cv2's error state, so without this
        # the test would classify whatever ran before it — the memory status
        # driven by the test above, for one.
        error.code = cv2.Error.StsError
        raise error

    monkeypatch.setattr(cv2, "imdecode", exploding)

    with pytest.raises(UndecodableImage):
        decode_rgb(_png_bytes(_rgb()), max_image_pixels=_CAP)


def test_the_decoded_image_is_rgb() -> None:
    """The decoder hands back BGR; what leaves here is RGB, and it is converted."""
    image = _rgb(red=200, green=20, blue=30)

    decoded = decode_rgb(_png_bytes(image), max_image_pixels=_CAP)

    assert np.array_equal(decoded, image)
    assert not np.array_equal(decoded, cv2.cvtColor(image, cv2.COLOR_RGB2BGR))
    assert decoded[0, 0].tolist() == [200, 20, 30]


def test_a_four_channel_image_is_decoded_to_three_channels() -> None:
    """A file with an alpha channel is still the ``HxWx3`` both callers require.

    ``IMREAD_COLOR`` is what fixes the shape: four-channel input decodes to a
    four-channel array under ``IMREAD_UNCHANGED``, and the face engine refuses
    anything that is not ``HxWx3``.
    """
    image = _rgb(red=200, green=20, blue=30)

    decoded = decode_rgb(_rgba_png_bytes(image), max_image_pixels=_CAP)

    assert decoded.shape == (_SIDE, _SIDE, 3)
    assert decoded[0, 0].tolist() == [200, 20, 30]


def test_the_decoded_raster_is_contiguous() -> None:
    """The array the engine gets is one dlib's binding will take.

    ``cv2.imdecode`` returns a fresh raster and ``cvtColor`` returns another, so
    this holds today without anyone arranging it. It is pinned because the
    failure when it stops holding is unreadable: ``face_recognition``'s binding
    takes a C-contiguous array, and handed a *view* it raises
    ``compute_face_descriptor(): incompatible function arguments`` — an error
    naming argument types, which points at the pixels or the weights rather than
    at the layout. Measured while writing this against
    ``tests/data/sample_face.jpg``: the same crop as a slice of the decoded
    image detects no face or raises, and as a contiguous array detects one every
    time.

    The risk this guards is a future decode that slices or transposes its way to
    an answer. Nothing does that now, and a decode that did would be quietly
    handing the detector an array it half-accepts — so the assertion is on the
    property the engine depends on rather than on the two OpenCV calls that
    happen to provide it.
    """
    decoded = decode_rgb(_png_bytes(_rgb()), max_image_pixels=_CAP)

    assert decoded.flags.c_contiguous
