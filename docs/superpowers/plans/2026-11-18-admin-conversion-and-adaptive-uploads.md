# Plan: admin conversion, adaptive uploads, remaining deferred work

Design: `docs/superpowers/specs/2026-11-18-admin-conversion-and-adaptive-uploads-design.md`.
Base commit: `8181e81` on `feat/frontend`.

## Gates

- [x] **S1. WASM format test.** magick-wasm 0.0.46 lists HEIC, HEIF, AVIF, TIFF, BMP, JXL, JP2, PSD and RAW (DNG, CR2, CR3, NEF, ARW, RAF, ORF, RW2) as readable. AVIF, TIFF, BMP, JXL, JP2 and PSD converted twice to identical bytes. HEIC and RAW could not be round-tripped because the build can't write them, so Task 2 must test real sample files.
- [x] **S2. B2 checksum test.** B2 enforces the checksum (400 `BadDigest`, nothing stored). Browser preflight is refused until the bucket has a CORS rule. Results are in the deferred design, section 3.

## Tasks

- [x] **Task 1.** `expires_in_seconds` on `/uploads`, server-side event search, Events page uses it. `13aa8e2`, `aee1cf9`, `cd9d43c`, reviewed.
- [x] **Task 2.** WASM conversion. `5f1bdea`, reviewed, 139 frontend tests pass. Real HEIC and DNG files converted in Chromium. CR2, CR3, NEF, ARW, RAF, ORF, RW2 and HEIF were not tried with real files.
- [x] **Task 3.** Adaptive upload concurrency. `f315329`, reviewed.
- [x] **Task 4.** Fresh upload links. `e79bea4`, reviewed.
- [x] **Task 5.** Event covers (backend). `4c66571`, reviewed, unit and integration tests pass.
- [x] **Task 6.** Storage-verified hash. `2ab3310`, reviewed, off by default. B2 refused a changed byte at 1 MB and at the 20 MiB limit.
- [x] **Task 7a.** Parked minor findings: frontend, Caddy, face-recognition. `efce93a`, `1a83a18`, `aa10892`, `58fb113`, reviewed, 113 frontend tests pass.
- [x] **Task 7b.** Parked minor findings: event-service. `a91dfa4` to `c4f7f89`, reviewed, unit and integration tests pass.
- [x] **Task 8.** Per-upload cover keys with a durable cleanup table. `c1f78f8`, `7485a7a`, `6947d9d`, reviewed, unit and integration tests pass. Covers passed in Chromium through the real Caddy against LocalStack, including the real sweep.

## Final

- [x] Event-service (unit and integration) and frontend suites pass on `a6f9a35`. Face-recognition's changed tests and ruff pass.
- [x] CodeRabbit run on the finished branch, twice. Its remaining cover findings are listed as known limits in the deferred design, section 1.
- [x] Browser runs in Chromium against LocalStack, the last one through the real Caddy at `3bcaec3`: all scenarios passed.
- [ ] A complete upload from the admin page to real B2. Not run.
