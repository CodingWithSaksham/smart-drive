"""
shared/exif.py

EXIF timestamp extraction.
Supports JPEG/TIFF native EXIF and PNG/WebP text chunks.
Falls back gracefully when EXIF is missing.
"""

from __future__ import annotations

import io
import logging

logger = logging.getLogger(__name__)


def extract_taken_at(image_bytes: bytes) -> int:
    """
    Extract photo capture timestamp from EXIF data.

    Returns unix timestamp in milliseconds, or 0 if unavailable.
    Runs synchronously — call in executor for async contexts.
    """
    try:
        return _extract_exif_ts(image_bytes)
    except Exception as e:
        logger.debug("EXIF extraction failed: %s", e)
        return 0


def _extract_exif_ts(data: bytes) -> int:
    """Try multiple EXIF extraction strategies."""

    try:
        from PIL import Image
        from PIL.ExifTags import TAGS

        img = Image.open(io.BytesIO(data))
        exif_data = img._getexif()  # type: ignore[attr-defined]
        if exif_data:
            for tag_id, value in exif_data.items():
                tag = TAGS.get(tag_id, tag_id)
                if tag in ("DateTimeOriginal", "DateTimeDigitized", "DateTime"):
                    return _parse_exif_datetime(str(value))
    except Exception:
        logger.exception(
            "EXIF extraction failed while reading image metadata (size=%d bytes): unable to parse timestamp fields",
            len(data),
        )

    # Strategy 2: piexif (faster for JPEG)
    try:
        import piexif

        exif = piexif.load(data)
        for ifd in ("Exif", "0th", "1st"):
            ifd_data = exif.get(ifd, {})
            for tag in (piexif.ExifIFD.DateTimeOriginal, piexif.ExifIFD.DateTimeDigitized):
                if tag in ifd_data:
                    raw = ifd_data[tag]
                    if isinstance(raw, bytes):
                        raw = raw.decode("ascii", errors="ignore")
                    return _parse_exif_datetime(raw)
    except Exception:
        logger.exception(
            "EXIF extraction failed while reading image metadata (size=%d bytes): unable to parse timestamp fields",
            len(data),
        )

    # Strategy 3: raw JPEG EXIF scan
    try:
        return _scan_jpeg_exif(data)
    except Exception:
        logger.exception(
            "EXIF extraction failed while reading image metadata (size=%d bytes): unable to parse timestamp fields",
            len(data),
        )

    return 0


def _parse_exif_datetime(s: str) -> int:
    """Parse 'YYYY:MM:DD HH:MM:SS' → unix ms."""
    import time

    s = s.strip().replace("\x00", "")
    try:
        t = time.strptime(s, "%Y:%m:%d %H:%M:%S")
        return int(time.mktime(t) * 1000)
    except ValueError:
        return 0


def _scan_jpeg_exif(data: bytes) -> int:
    """
    Lightweight JPEG EXIF scanner — no PIL required.
    Looks for 'DateTimeOriginal' string pattern directly.
    """
    marker = b"DateTimeOriginal\x00"
    pos = data.find(marker)
    if pos == -1:
        return 0
    # The datetime string starts right after the null terminator
    start = pos + len(marker)
    raw = data[start : start + 19].decode("ascii", errors="ignore")
    return _parse_exif_datetime(raw)
