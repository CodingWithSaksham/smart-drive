package utils

import (
	"crypto/sha256"
	"encoding/base64"
)

// ValidSHA256 reports whether value is the canonical standard base64 of a SHA-256.
//
// Strict, so a digest has one spelling: a lenient decoder would let two strings for
// the same bytes pass as two photos and meet only at the unique index. The decoder
// still skips CR and LF, so the round trip is what proves the string is canonical.
func ValidSHA256(value string) bool {
	digest, err := base64.StdEncoding.Strict().DecodeString(value)
	return err == nil && len(digest) == sha256.Size && value == base64.StdEncoding.EncodeToString(digest)
}
