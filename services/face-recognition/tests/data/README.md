# Test data

## `sample_face.jpg`

The one real photograph in this repository. `tests/smoke/test_smoke_inference.py` runs
the actual dlib model over it, so it is committed rather than downloaded during
a test run: the smoke test must be able to fail because the *engine* broke, not
because the network was unavailable.

| | |
|---|---|
| Subject | Astronaut Michael A. Baker, official NASA portrait (S85-41895, October 1985) |
| Author | NASA (work of a US federal government employee, made in the course of official duties) |
| Source page | <https://commons.wikimedia.org/wiki/File:Official_Portrait_-_Astronaut_Michael_A._Baker.jpg> |
| Original | <https://images.nasa.gov/details-s85-41895> (NASA Image and Video Library) |
| Retrieved from | `https://commons.wikimedia.org/wiki/Special:FilePath/Official%20Portrait%20-%20Astronaut%20Michael%20A.%20Baker.jpg?width=500` |
| Licence | Public domain — [`{{PD-USGov-NASA}}`](https://commons.wikimedia.org/wiki/Template:PD-USGov-NASA) |
| Date retrieved | 2026-10-11 |
| File | JPEG, 500 × 625, 70,494 bytes |
| SHA-256 | `4328cc7628483fbd682322b41be30ed2d9754d4d1d475d0746880af7d36d5cb4` |

### Why it is public domain

The portrait is a work of the United States federal government: NASA produced
it through its own photographer and publishes it through the NASA Image and
Video Library. Under [17 U.S.C. § 105](https://www.law.cornell.edu/uscode/text/17/105),
copyright protection is unavailable for works of the US federal government, so
the image is in the public domain **in the United States**. That is the
jurisdiction this file is relied on under: section 105 is a US statute and does
not by itself settle the position elsewhere, and NASA notes that its works may
be protected by copyright in other countries. Wikimedia Commons records the file
under the `{{PD-USGov-NASA}}` template, whose rationale is the US one.

### What was downloaded

The committed file is the Wikimedia thumbnail renderer's 500-pixel-wide
rendering, byte for byte — not a local re-encode, crop or resize. The
full-resolution original on Commons is 2400 × 3000 and 5.2 MB; this fixture is
70 KB, well inside the 500 KB `.pre-commit-config.yaml` limit and small enough
not to weigh on every clone.

The face occupies 107 × 107 pixels at this size. dlib's HOG detector holds up
until the face falls to roughly 52 pixels, so there is about a 2× margin before
detection becomes the fragile part of the smoke test.

### Replacing it

Anything committed here must be a decodable image holding exactly one
front-facing face. `tests/smoke/test_smoke_inference.py` enforces that, so a bad
replacement fails the suite rather than passing quietly. Record the source URL,
the author, the licence and the retrieval date in this file when replacing it.

That is not hypothetical: an earlier version of this file was a 2,009-byte
Wikimedia HTML error page saved under a `.jpg` name. Nothing decoded it, so
nothing noticed until the smoke test was restored.
