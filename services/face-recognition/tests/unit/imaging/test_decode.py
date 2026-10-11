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

import io
from typing import Any

import cv2
import numpy as np
import pytest
from PIL import Image

from imaging.decode import (
    DecodeError,
    TooManyPixels,
    UndecodableImage,
    UnknownImageSize,
    decode_rgb,
)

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
    ``permanent`` flag here would be a third vocabulary neither caller records.
    """
    for error in (UndecodableImage, TooManyPixels, UnknownImageSize):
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


def test_a_decoder_that_raises_is_undecodable(monkeypatch: pytest.MonkeyPatch) -> None:
    """``imdecode`` raising is a refusal of the bytes, not an untyped escape.

    It raises rather than answering ``None`` for an empty buffer, so the library
    has both failure modes; a decoder failure that escaped here would reach a
    consumer as an unclassifiable cv2 error.
    """

    def exploding(*args: Any, **kwargs: Any) -> Any:
        raise cv2.error("the decoder refused the stream")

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
