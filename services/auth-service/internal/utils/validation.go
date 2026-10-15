package utils

import (
	"errors"
	"fmt"
	"regexp"
)

var (
	emailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)
	// Package-level like emailRegex: this one guards every verify-otp call, so
	// compiling it per call is work the caller pays on each login.
	otpRegex = regexp.MustCompile(`^\d{6}$`)
)

// InvalidInputError is a refusal of the caller's own input: an unparseable
// email, a password outside the accepted length, a code that is not six digits.
// The HTTP layer answers 400 for it, where every other error a service hands
// back is this service failing and stays a 500. Its text is the message the
// user reads, so Error() is exactly that text and nothing is prefixed to it.
type InvalidInputError string

func (e InvalidInputError) Error() string { return string(e) }

// IsInvalidInput reports whether err is the caller's own malformed input rather
// than something failing inside this service, so the HTTP layer can pick 400
// over 500 without matching on message text.
func IsInvalidInput(err error) bool {
	var invalid InvalidInputError
	return errors.As(err, &invalid)
}

/*
Validate email format

Args:

	email (string): Email address to validate

Returns:

	error: Validation error if email is invalid
*/
func ValidateEmail(email string) error {
	if email == "" {
		return InvalidInputError("email is required")
	}
	if !emailRegex.MatchString(email) {
		return InvalidInputError("invalid email format")
	}
	return nil
}

// maxPasswordBytes is bcrypt's own limit: it will not hash a longer password,
// it answers ErrPasswordTooLong. Nothing longer than this can be stored — the
// hasher errors rather than truncating — so refusing it here locks nobody out.
//
// The limit is in bytes, not characters, and len() on a string counts bytes.
const maxPasswordBytes = 72

/*
Validate password strength

Args:

	password (string): Password to validate

Returns:

	error: Validation error if password doesn't meet requirements

Password must be at least 8 characters long and at most 72 bytes long
*/
func ValidatePassword(password string) error {
	if password == "" {
		return InvalidInputError("password is required")
	}
	if len(password) < 8 {
		return InvalidInputError("password must be at least 8 characters long")
	}
	// A hand-rolled rune count would let a 25-character password of three-byte
	// runes through to a hasher that counts bytes and refuses it as a fault.
	if len(password) > maxPasswordBytes {
		return InvalidInputError(fmt.Sprintf("password must be at most %d bytes long", maxPasswordBytes))
	}
	return nil
}

/*
Validate OTP format

Args:

	otp (string): OTP code to validate

Returns:

	error: Validation error if OTP format is invalid

OTP must be exactly 6 digits
*/
func ValidateOTP(otp string) error {
	if otp == "" {
		return InvalidInputError("OTP is required")
	}
	if len(otp) != 6 {
		return InvalidInputError("OTP must be 6 digits")
	}
	if !otpRegex.MatchString(otp) {
		return InvalidInputError("OTP must contain only digits")
	}
	return nil
}
