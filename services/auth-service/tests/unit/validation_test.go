package unit_test

import (
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
)

func TestValidateEmail(t *testing.T) {
	tests := []struct {
		name    string
		email   string
		wantErr bool
	}{
		{
			name:    "valid email",
			email:   "user@example.com",
			wantErr: false,
		},
		{
			name:    "valid email with subdomain",
			email:   "user@mail.example.com",
			wantErr: false,
		},
		{
			name:    "valid email with plus",
			email:   "user+tag@example.com",
			wantErr: false,
		},
		{
			name:    "valid email with dots",
			email:   "first.last@example.com",
			wantErr: false,
		},
		{
			name:    "valid email with numbers",
			email:   "user123@example123.com",
			wantErr: false,
		},
		{
			name:    "empty email",
			email:   "",
			wantErr: true,
		},
		{
			name:    "missing @",
			email:   "userexample.com",
			wantErr: true,
		},
		{
			name:    "missing domain",
			email:   "user@",
			wantErr: true,
		},
		{
			name:    "missing local part",
			email:   "@example.com",
			wantErr: true,
		},
		{
			name:    "missing TLD",
			email:   "user@example",
			wantErr: true,
		},
		{
			name:    "invalid characters",
			email:   "user name@example.com",
			wantErr: true,
		},
		{
			name:    "multiple @",
			email:   "user@@example.com",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := utils.ValidateEmail(tt.email)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateEmail() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidatePassword(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		password string
		wantErr  bool
	}{
		{
			name:     "valid password - 8 chars",
			password: "12345678",
			wantErr:  false,
		},
		{
			name:     "valid password - complex",
			password: "SecurePass123!@#",
			wantErr:  false,
		},
		{
			name:     "valid password - long",
			password: "ThisIsAVeryLongPasswordThatShouldStillBeValid123",
			wantErr:  false,
		},
		{
			name:     "invalid password - too short (7 chars)",
			password: "1234567",
			wantErr:  true,
		},
		{
			name:     "invalid password - 1 char",
			password: "a",
			wantErr:  true,
		},
		{
			name:     "invalid password - empty",
			password: "",
			wantErr:  true,
		},
		// bcrypt hashes at most 72 bytes, and errors rather than truncating
		// above that. The limit is 72 bytes, not 72 characters, so these three
		// rows pin both the boundary and the unit: a rune count accepts the
		// 75-byte row and rejects the 72-byte one, which is backwards.
		{
			name:     "valid password - exactly 72 bytes",
			password: strings.Repeat("a", 72),
			wantErr:  false,
		},
		{
			name:     "invalid password - 73 bytes",
			password: strings.Repeat("a", 73),
			wantErr:  true,
		},
		{
			name:     "valid password - 24 three-byte characters (72 bytes)",
			password: strings.Repeat("€", 24),
			wantErr:  false,
		},
		{
			name:     "invalid password - 25 three-byte characters (75 bytes)",
			password: strings.Repeat("€", 25),
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := utils.ValidatePassword(tt.password)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidatePassword() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidateOTP(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		otp     string
		wantErr bool
	}{
		{
			name:    "valid OTP - all zeros",
			otp:     "000000",
			wantErr: false,
		},
		{
			name:    "valid OTP - mixed digits",
			otp:     "123456",
			wantErr: false,
		},
		{
			name:    "valid OTP - all nines",
			otp:     "999999",
			wantErr: false,
		},
		{
			name:    "invalid OTP - too short (5 digits)",
			otp:     "12345",
			wantErr: true,
		},
		{
			name:    "invalid OTP - too long (7 digits)",
			otp:     "1234567",
			wantErr: true,
		},
		{
			name:    "invalid OTP - contains letters",
			otp:     "12345a",
			wantErr: true,
		},
		{
			name:    "invalid OTP - contains special chars",
			otp:     "12345!",
			wantErr: true,
		},
		{
			name:    "invalid OTP - contains spaces",
			otp:     "123 456",
			wantErr: true,
		},
		{
			name:    "invalid OTP - empty",
			otp:     "",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := utils.ValidateOTP(tt.otp)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateOTP() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestValidationErrorMessages(t *testing.T) {
	t.Parallel()

	// Test that error messages are informative
	tests := []struct {
		name            string
		validationFunc  func() error
		expectedMessage string
	}{
		{
			name:            "empty email",
			validationFunc:  func() error { return utils.ValidateEmail("") },
			expectedMessage: "email is required",
		},
		{
			name:            "invalid email format",
			validationFunc:  func() error { return utils.ValidateEmail("invalid") },
			expectedMessage: "invalid email format",
		},
		{
			name:            "empty password",
			validationFunc:  func() error { return utils.ValidatePassword("") },
			expectedMessage: "password is required",
		},
		{
			name:            "short password",
			validationFunc:  func() error { return utils.ValidatePassword("short") },
			expectedMessage: "password must be at least 8 characters long",
		},
		{
			// The message says bytes because that is what the limit is: a
			// 25-character password of three-byte runes is over it.
			name:            "oversized password",
			validationFunc:  func() error { return utils.ValidatePassword(strings.Repeat("a", 73)) },
			expectedMessage: "password must be at most 72 bytes long",
		},
		{
			name:            "empty OTP",
			validationFunc:  func() error { return utils.ValidateOTP("") },
			expectedMessage: "OTP is required",
		},
		{
			name:            "wrong length OTP",
			validationFunc:  func() error { return utils.ValidateOTP("123") },
			expectedMessage: "OTP must be 6 digits",
		},
		{
			name:            "non-digit OTP",
			validationFunc:  func() error { return utils.ValidateOTP("12345a") },
			expectedMessage: "OTP must contain only digits",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.validationFunc()
			if err == nil {
				t.Errorf("Expected error but got nil")
				return
			}
			if err.Error() != tt.expectedMessage {
				t.Errorf("Expected error message %q, got %q", tt.expectedMessage, err.Error())
			}
		})
	}
}
