package unit_test

import (
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
)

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
