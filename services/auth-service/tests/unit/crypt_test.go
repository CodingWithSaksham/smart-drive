package unit_test

import (
	"regexp"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
)

func TestHashPassword(t *testing.T) {
	tests := []struct {
		name     string
		password string
		wantErr  bool
	}{
		{
			name:     "valid password",
			password: "SecurePass123!",
			wantErr:  false,
		},
		{
			name:     "short password",
			password: "short",
			wantErr:  false,
		},
		{
			name:     "empty password",
			password: "",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hash, err := utils.HashPassword(tt.password)
			if (err != nil) != tt.wantErr {
				t.Errorf("HashPassword() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr && hash == "" {
				t.Error("HashPassword() returned empty hash")
			}
			if !tt.wantErr && hash == tt.password {
				t.Error("HashPassword() returned plaintext password")
			}
		})
	}
}

func TestCheckPasswordHash(t *testing.T) {
	password := "TestPassword123!"
	hash, err := utils.HashPassword(password)
	if err != nil {
		t.Fatalf("Failed to hash password: %v", err)
	}

	tests := []struct {
		name     string
		password string
		hash     string
		want     bool
	}{
		{
			name:     "correct password",
			password: password,
			hash:     hash,
			want:     true,
		},
		{
			name:     "incorrect password",
			password: "WrongPassword123!",
			hash:     hash,
			want:     false,
		},
		{
			name:     "empty password",
			password: "",
			hash:     hash,
			want:     false,
		},
		{
			name:     "invalid hash",
			password: password,
			hash:     "invalid_hash",
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := utils.CheckPasswordHash(tt.password, tt.hash)
			if got != tt.want {
				t.Errorf("CheckPasswordHash() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGenerateOTP(t *testing.T) {
	t.Parallel()
	otpRegex := regexp.MustCompile(`^\d{6}$`)

	for i := 0; i < 100; i++ {
		otp, err := utils.GenerateOTP()
		if err != nil {
			t.Fatalf("GenerateOTP() error = %v", err)
		}
		if !otpRegex.MatchString(otp) {
			t.Errorf("GenerateOTP() = %v, want 6 digits", otp)
		}
	}

	// Test uniqueness (should generate different values)
	otp1, _ := utils.GenerateOTP()
	otp2, _ := utils.GenerateOTP()
	otp3, _ := utils.GenerateOTP()

	// Very unlikely all three are the same
	if otp1 == otp2 && otp2 == otp3 {
		t.Error("GenerateOTP() generated same value three times, likely not random")
	}
}

func TestHashToken(t *testing.T) {
	tests := []struct {
		name  string
		token string
	}{
		{
			name:  "normal token",
			token: "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.test",
		},
		{
			name:  "short token",
			token: "abc123",
		},
		{
			name:  "empty token",
			token: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			hash := utils.HashToken(tt.token)
			if hash == "" {
				t.Error("HashToken() returned empty hash")
			}
			if hash == tt.token {
				t.Error("HashToken() returned plaintext token")
			}

			// Hash should be deterministic
			hash2 := utils.HashToken(tt.token)
			if hash != hash2 {
				t.Error("HashToken() is not deterministic")
			}

			// Different tokens should produce different hashes
			if tt.token != "" {
				differentToken := tt.token + "x"
				differentHash := utils.HashToken(differentToken)
				if hash == differentHash {
					t.Error("HashToken() produced same hash for different tokens")
				}
			}
		})
	}
}

func TestHashPasswordDifferentResults(t *testing.T) {
	t.Parallel()
	password := "SamePassword123!"

	hash1, err := utils.HashPassword(password)
	if err != nil {
		t.Fatalf("Failed to hash password: %v", err)
	}

	hash2, err := utils.HashPassword(password)
	if err != nil {
		t.Fatalf("Failed to hash password: %v", err)
	}

	// Bcrypt should generate different hashes for the same password (due to salt)
	if hash1 == hash2 {
		t.Error("HashPassword() generated same hash twice, salt not working")
	}

	// Both should still verify correctly
	if !utils.CheckPasswordHash(password, hash1) {
		t.Error("First hash doesn't verify")
	}
	if !utils.CheckPasswordHash(password, hash2) {
		t.Error("Second hash doesn't verify")
	}
}
