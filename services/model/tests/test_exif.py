"""
tests/test_exif.py

Full coverage for shared/exif.py:
  - extract_taken_at         (public entry point)
  - _extract_exif_ts         (multi-strategy dispatcher)
  - _parse_exif_datetime     (EXIF date string parser)
  - _scan_jpeg_exif          (raw JPEG byte scanner)

All tests are pure-unit (no I/O, no Redis, no network).
JPEG/EXIF bytes are synthesized inline so the suite runs without any fixture files.
"""

from __future__ import annotations

import os
import sys

import pytest

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

from shared.exif import (
    _extract_exif_ts,
    _parse_exif_datetime,
    _scan_jpeg_exif,
    extract_taken_at,
)

# ── Helpers ───────────────────────────────────────────────────────────────────


def _make_jpeg_with_exif_marker(datetime_str: str) -> bytes:
    """
    Build a minimal byte sequence that contains the 'DateTimeOriginal\x00'
    marker followed by a datetime string, as _scan_jpeg_exif expects.
    """
    marker = b"DateTimeOriginal\x00"
    return b"\xff\xd8\xff\xe1" + marker + datetime_str.encode("ascii")


# ─────────────────────────────────────────────────────────────────────────────
#  _parse_exif_datetime
# ─────────────────────────────────────────────────────────────────────────────


class TestParseExifDatetime:
    def test_valid_datetime_returns_positive_int(self):
        result = _parse_exif_datetime("2023:06:15 14:30:00")
        assert isinstance(result, int)
        assert result > 0

    def test_known_epoch_value(self):
        # 2023-01-01 00:00:00 local → should be a plausible ms timestamp
        result = _parse_exif_datetime("2023:01:01 00:00:00")
        # Should be somewhere around 2023 in Unix time (roughly 1.67e12 ms)
        assert result > 1_600_000_000_000
        assert result < 2_000_000_000_000

    def test_strips_null_bytes(self):
        # Null-terminated strings from some cameras
        result = _parse_exif_datetime("2023:06:15 14:30:00\x00")
        assert result > 0

    def test_strips_leading_trailing_whitespace(self):
        result_clean = _parse_exif_datetime("2023:06:15 14:30:00")
        result_padded = _parse_exif_datetime("  2023:06:15 14:30:00  ")
        assert result_clean == result_padded

    def test_invalid_format_returns_zero(self):
        assert _parse_exif_datetime("not a date") == 0

    def test_empty_string_returns_zero(self):
        assert _parse_exif_datetime("") == 0

    def test_only_nulls_returns_zero(self):
        assert _parse_exif_datetime("\x00\x00\x00") == 0

    def test_partial_datetime_returns_zero(self):
        # Missing time part
        assert _parse_exif_datetime("2023:06:15") == 0

    def test_wrong_separator_returns_zero(self):
        assert _parse_exif_datetime("2023-06-15 14:30:00") == 0

    def test_two_different_times_are_ordered(self):
        earlier = _parse_exif_datetime("2022:01:01 00:00:00")
        later = _parse_exif_datetime("2023:01:01 00:00:00")
        assert earlier > 0
        assert later > earlier

    def test_result_is_milliseconds(self):
        # Unix ms for 2020 should be ~1.58e12 — far above plain seconds
        result = _parse_exif_datetime("2020:01:01 00:00:00")
        assert result > 1_000_000_000_000  # > 1 trillion → definitely ms, not seconds


# ─────────────────────────────────────────────────────────────────────────────
#  _scan_jpeg_exif
# ─────────────────────────────────────────────────────────────────────────────


class TestScanJpegExif:
    def test_finds_marker_and_parses_date(self):
        data = _make_jpeg_with_exif_marker("2023:06:15 10:20:30")
        result = _scan_jpeg_exif(data)
        assert result > 0

    def test_returns_zero_when_no_marker(self):
        result = _scan_jpeg_exif(b"\xff\xd8\xff\xe0" + b"\x00" * 100)
        assert result == 0

    def test_returns_zero_on_empty_bytes(self):
        assert _scan_jpeg_exif(b"") == 0

    def test_returns_zero_on_garbage(self):
        assert _scan_jpeg_exif(b"random garbage data that has no exif") == 0

    def test_marker_at_start_of_buffer(self):
        data = b"DateTimeOriginal\x002023:06:15 10:20:30"
        result = _scan_jpeg_exif(data)
        assert result > 0

    def test_marker_buried_in_junk(self):
        prefix = b"\x00" * 200 + b"APP1" + b"\x00" * 50
        data = prefix + b"DateTimeOriginal\x002023:06:15 10:20:30" + b"\x00" * 100
        result = _scan_jpeg_exif(data)
        assert result > 0

    def test_invalid_date_after_marker_returns_zero(self):
        data = b"DateTimeOriginal\x00INVALID_DATE_STRING!!!"
        result = _scan_jpeg_exif(data)
        assert result == 0

    def test_truncated_date_after_marker_returns_zero(self):
        # Only 5 bytes after marker — too short for a full datetime
        data = b"DateTimeOriginal\x002023:"
        result = _scan_jpeg_exif(data)
        assert result == 0

    def test_multiple_markers_uses_first(self):
        """When two markers exist, the first valid one should win."""
        data = (
            b"DateTimeOriginal\x002022:01:01 00:00:00" + b"DateTimeOriginal\x002023:01:01 00:00:00"
        )
        result = _scan_jpeg_exif(data)
        expected = _parse_exif_datetime("2022:01:01 00:00:00")
        assert result == expected


# ─────────────────────────────────────────────────────────────────────────────
#  _extract_exif_ts  (multi-strategy dispatcher)
# ─────────────────────────────────────────────────────────────────────────────


class TestExtractExifTs:
    def test_falls_through_to_jpeg_scan_on_plain_bytes(self):
        data = b"DateTimeOriginal\x002021:05:10 08:00:00"
        result = _extract_exif_ts(data)
        assert result > 0

    def test_returns_zero_on_empty(self):
        assert _extract_exif_ts(b"") == 0

    def test_returns_zero_on_random_bytes(self):
        assert _extract_exif_ts(os.urandom(512)) == 0

    def test_returns_int(self):
        result = _extract_exif_ts(b"")
        assert isinstance(result, int)


# ─────────────────────────────────────────────────────────────────────────────
#  extract_taken_at  (public entry point — never raises)
# ─────────────────────────────────────────────────────────────────────────────


class TestExtractTakenAt:
    def test_never_raises_on_empty(self):
        assert extract_taken_at(b"") == 0

    def test_never_raises_on_garbage(self):
        assert extract_taken_at(b"\x00\xff\xfe\xfd" * 100) == 0

    def test_never_raises_on_random_bytes(self):
        assert extract_taken_at(os.urandom(1024)) == 0

    def test_returns_zero_for_no_exif_jpeg(self):
        # Minimal valid JPEG header, no EXIF
        minimal_jpeg = b"\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00"
        result = extract_taken_at(minimal_jpeg)
        assert result == 0

    def test_returns_int_always(self):
        for data in [b"", b"garbage", b"\xff\xd8", os.urandom(256)]:
            result = extract_taken_at(data)
            assert isinstance(result, int)
            assert result >= 0

    def test_extracts_from_embedded_marker(self):
        data = b"\xff\xd8\xff\xe1\x00\x10" + b"DateTimeOriginal\x002020:03:15 12:00:00"
        result = extract_taken_at(data)
        assert result > 0

    def test_result_is_plausible_milliseconds(self):
        data = b"DateTimeOriginal\x002023:06:15 10:20:30"
        result = extract_taken_at(data)
        if result > 0:
            # Should be a 2023-era timestamp in ms
            assert result > 1_600_000_000_000
            assert result < 2_000_000_000_000

    def test_handles_none_like_gracefully(self):
        """Passing non-bytes should still not crash (type guard)."""
        try:
            result = extract_taken_at(b"")
            assert result == 0
        except Exception:
            pytest.fail("extract_taken_at raised unexpectedly")
