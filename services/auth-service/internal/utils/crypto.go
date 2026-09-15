package utils

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/big"

	"golang.org/x/crypto/bcrypt"
)

const bcryptCost = 12

/*
Hash password using bcrypt

Args:

	password (string): Plain text password

Returns:

	string: Hashed password
	error: Hashing error if failed
*/
func HashPassword(password string) (string, error) {
	bytes, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", fmt.Errorf("failed to hash password: %w", err)
	}
	return string(bytes), nil
}

/*
Verify password against hash

Args:

	password (string): Plain text password
	hash (string): Bcrypt hash

Returns:

	bool: True if password matches hash
*/
func CheckPasswordHash(password, hash string) bool {
	err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
	return err == nil
}

/*
Generate a 6-digit OTP code

Returns:

	string: 6-digit OTP code
	error: Random generation error if failed
*/
func GenerateOTP() (string, error) {
	max := big.NewInt(1000000)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		return "", fmt.Errorf("failed to generate OTP: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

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
