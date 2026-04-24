package utils

import (
	"fmt"
	"regexp"
)

var emailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)

/*
Validate email format

Args:

	email (string): Email address to validate

Returns:

	error: Validation error if email is invalid
*/
func ValidateEmail(email string) error {
	if email == "" {
		return fmt.Errorf("email is required")
	}
	if !emailRegex.MatchString(email) {
		return fmt.Errorf("invalid email format")
	}
	return nil
}

/*
Validate password strength

Args:

	password (string): Password to validate

Returns:

	error: Validation error if password doesn't meet requirements

Password must be at least 8 characters long
*/
func ValidatePassword(password string) error {
	if password == "" {
		return fmt.Errorf("password is required")
	}
	if len(password) < 8 {
		return fmt.Errorf("password must be at least 8 characters long")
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
		return fmt.Errorf("OTP is required")
	}
	if len(otp) != 6 {
		return fmt.Errorf("OTP must be 6 digits")
	}
	otpRegex := regexp.MustCompile(`^\d{6}$`)
	if !otpRegex.MatchString(otp) {
		return fmt.Errorf("OTP must contain only digits")
	}
	return nil
}
