package utils

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

/*
Generate a high-entropy, URL-safe token.

Used for OAuth exchange codes and the cookie value they are bound to — both
need to be unguessable, and the code additionally has to survive a URL.

Returns:

	string: 32 random bytes, base64url encoded without padding
	error: Random generation error if failed
*/
func GenerateSecureToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("failed to generate secure token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

/*
Hash a token using SHA-256

Args:

	token (string): Token to hash

Returns:

	string: Hexadecimal hash of token

Used for storing refresh tokens and JTI in Redis blacklist
*/
func HashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}
