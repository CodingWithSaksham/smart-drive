// Package imagefmt identifies an image container from the leading bytes of an
// upload.
//
// It is a cheap gate, not proof that the bytes decode. A truncated PNG carries
// a valid signature and passes Sniff; only a real decoder can refuse it. The
// check exists to reject the formats the product does not accept (and obvious
// non-images) before a job is queued, not to certify the file.
package imagefmt

import (
	"bytes"
	"errors"
)

// Format identifies an accepted image container.
type Format string

const (
	FormatJPEG Format = "jpeg"
	FormatPNG  Format = "png"
	FormatWebP Format = "webp"
	FormatGIF  Format = "gif"
)

// ErrUnsupported reports that the leading bytes match no accepted format.
var ErrUnsupported = errors.New("unsupported image format")

var (
	magicJPEG   = []byte{0xFF, 0xD8, 0xFF}
	magicPNG    = []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	magicRIFF   = []byte("RIFF")
	magicWEBP   = []byte("WEBP")
	magicGIF87a = []byte("GIF87a")
	magicGIF89a = []byte("GIF89a")
)

// Sniff reports the format the leading bytes belong to.
//
// It reads only what the signatures need — 12 bytes is enough for every format
// here — so a caller can answer this from a ranged read of an object's head
// rather than downloading it. Anything shorter than a signature it needs, or
// matching none of them, is ErrUnsupported.
func Sniff(prefix []byte) (Format, error) {
	switch {
	case bytes.HasPrefix(prefix, magicJPEG):
		return FormatJPEG, nil
	case bytes.HasPrefix(prefix, magicPNG):
		return FormatPNG, nil
	case len(prefix) >= 12 && bytes.HasPrefix(prefix, magicRIFF) && bytes.Equal(prefix[8:12], magicWEBP):
		// RIFF alone is also AVI and WAV, so both halves are required.
		return FormatWebP, nil
	case bytes.HasPrefix(prefix, magicGIF87a), bytes.HasPrefix(prefix, magicGIF89a):
		return FormatGIF, nil
	default:
		return "", ErrUnsupported
	}
}

// String returns the format name, e.g. "jpeg".
func (f Format) String() string { return string(f) }
