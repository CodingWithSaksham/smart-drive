package utils

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func TestValidSHA256(t *testing.T) {
	digest := sha256.Sum256([]byte("x"))
	good := base64.StdEncoding.EncodeToString(digest[:])
	short := sha256.Sum256([]byte("x"))

	// Bytes chosen so the standard and URL-safe spellings differ.
	urlSafe := base64.URLEncoding.EncodeToString([]byte{0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff, 0xfe, 0xfb, 0xff})

	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"canonical digest", good, true},
		{"empty", "", false},
		{"url-safe alphabet", urlSafe, false},
		{"unpadded", base64.RawStdEncoding.EncodeToString(digest[:]), false},
		{"embedded newline", good[:10] + "\n" + good[10:], false},
		{"31 bytes", base64.StdEncoding.EncodeToString(short[:31]), false},
	}
	for _, c := range cases {
		if got := ValidSHA256(c.value); got != c.want {
			t.Errorf("%s: ValidSHA256(%q) = %v, want %v", c.name, c.value, got, c.want)
		}
	}
}
