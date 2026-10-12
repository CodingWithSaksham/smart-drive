package imagefmt

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"testing"
)

// encodeImage produces real encoder output, so the "accepted" cases are actual
// files rather than hand-copied magic numbers.
func encodeImage(t *testing.T, encode func(io.Writer, image.Image) error) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	var buf bytes.Buffer
	if err := encode(&buf, img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	return buf.Bytes()
}

func TestSniff(t *testing.T) {
	realJPEG := encodeImage(t, func(w io.Writer, m image.Image) error { return jpeg.Encode(w, m, nil) })
	realPNG := encodeImage(t, func(w io.Writer, m image.Image) error { return png.Encode(w, m) })
	realGIF := encodeImage(t, func(w io.Writer, m image.Image) error { return gif.Encode(w, m, nil) })

	tests := []struct {
		name   string
		prefix []byte
		want   Format
	}{
		// Accepted formats, from real encoders.
		{"jpeg encoder output", realJPEG, FormatJPEG},
		{"png encoder output", realPNG, FormatPNG},
		{"gif encoder output", realGIF, FormatGIF},

		// Accepted formats, bare signatures.
		{"jpeg signature", []byte{0xFF, 0xD8, 0xFF, 0xE0}, FormatJPEG},
		{"jpeg signature bare", []byte{0xFF, 0xD8, 0xFF}, FormatJPEG},
		{"png signature", []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, FormatPNG},
		{"png signature with IHDR", []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}, FormatPNG},
		{"webp", []byte("RIFF\x24\x00\x00\x00WEBPVP8 "), FormatWebP},
		{"webp exactly 12 bytes", []byte("RIFF\x00\x00\x00\x00WEBP"), FormatWebP},
		{"gif87a", []byte("GIF87a"), FormatGIF},
		{"gif89a", []byte("GIF89a"), FormatGIF},

		// Truncated signatures: never accepted.
		{"jpeg truncated to two bytes", []byte{0xFF, 0xD8}, Format("")},
		{"jpeg truncated to one byte", []byte{0xFF}, Format("")},
		{"png truncated to seven bytes", realPNG[:7], Format("")},
		{"gif truncated", []byte("GIF89"), Format("")},
		{"webp truncated before the marker", []byte("RIFF\x24\x00\x00\x00WEB"), Format("")},

		// Other containers, including the ones converted client-side.
		{"riff but not webp (avi)", []byte("RIFF\x24\x00\x00\x00AVI LIST"), Format("")},
		{"riff but not webp (wav)", []byte("RIFF\x24\x00\x00\x00WAVEfmt "), Format("")},
		{"heic", []byte("\x00\x00\x00\x18ftypheic"), Format("")},
		{"avif", []byte("\x00\x00\x00\x1cftypavif"), Format("")},
		{"tiff little endian", []byte{'I', 'I', 0x2A, 0x00}, Format("")},
		{"bmp", []byte{'B', 'M'}, Format("")},
		{"zip", []byte{'P', 'K', 0x03, 0x04}, Format("")},
		{"pdf", []byte("%PDF-"), Format("")},
		{"plain text", []byte("this is not an image"), Format("")},

		// Degenerate input.
		{"empty", []byte{}, Format("")},
		{"nil", nil, Format("")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Sniff(tt.prefix)

			if tt.want == Format("") {
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("Sniff(%q) error = %v, want ErrUnsupported", tt.prefix, err)
				}
				if got != Format("") {
					t.Fatalf("Sniff(%q) = %q, want no format", tt.prefix, got)
				}
				return
			}

			if err != nil {
				t.Fatalf("Sniff(%q) unexpected error: %v", tt.prefix, err)
			}
			if got != tt.want {
				t.Fatalf("Sniff(%q) = %q, want %q", tt.prefix, got, tt.want)
			}
		})
	}
}
