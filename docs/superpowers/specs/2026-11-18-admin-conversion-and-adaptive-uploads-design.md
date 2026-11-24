# Design: admin image conversion, adaptive uploads, remaining deferred work

Follows `2026-11-18-frontend-backend-gaps-design.md`. Event covers, fresh upload links and the
storage-verified hash are specified in `2026-11-18-event-covers-and-upload-relinks-design.md`; this
document records what changed about them and adds the two new features.

## Intent

An admin should be able to drop whatever a camera or phone produced and have it upload, at the
fastest pace their connection sustains. The server keeps accepting only JPEG, PNG, WebP and GIF, so
conversion happens in the admin's browser.

## Decisions

| Topic | Decision | Decided by |
|---|---|---|
| Conversion location | Admin browser, WASM | User |
| Concurrency | Measured live from real uploads | User |
| Storage-verified hash | Test on real B2 first, build only if B2 enforces it | User |
| Event cover | Separate upload | User |
| Library | `@imagemagick/magick-wasm`, pending the format test | Builder |
| Output | JPEG quality 92, orientation applied, flattened on white, first frame | Builder |

## Approaches considered for concurrency

- **Live measurement (chosen).** Works in every browser, needs no extra data, follows a connection
  that changes mid-run.
- **Speed test first.** Needs a test object and goes stale during a long run.
- **`navigator.connection.downlink`.** Chromium only, capped at 10 Mbps, and estimates download speed.

## Conversion

- Anything whose browser-reported type is not accepted goes to the decoder. The decoder decides,
  because browsers often report an empty type for HEIC.
- One lazily created module Worker converts one file at a time, so the 5.4 MB gzipped library is
  downloaded only when needed and only by admins.
- The hash and thumbnail are made from the **converted** bytes, because `/complete` re-hashes what is
  stored. Fixed encoder settings make re-selecting a file produce the same bytes, so dedup still works.
- Selections containing conversions use batches of 10, so converted copies don't accumulate in memory.
- Files over 20 MB or 50 megapixels fail individually before any request.

## Adaptive concurrency

Start at 2, range 1 to 6 (the browser's per-host connection limit on HTTP/1.1). Each window lasts as
many completed PUTs as the current limit.

| Observation | Change |
|---|---|
| First window, no baseline | +1 |
| Rate at least 10% above the previous window | +1 |
| Rate at least 10% below the previous window | -1 |
| Any failed PUT | Halve, and drop the baseline |

The window's elapsed time counts only time with at least one PUT in flight. `/complete` can take many
seconds while the server re-hashes, and that is not a slow network.

## Non-goals

- Keeping the original HEIC or RAW file. Only the converted copy is stored.
- Forcing users to re-register their face after a model upgrade.

## Risks

- HEIC decoding ships LGPL components (libheif, libde265), and HEVC is patent-encumbered. Check this
  before a commercial launch.
- Browser memory is the limit for very large RAW files. A failure affects only that file.
