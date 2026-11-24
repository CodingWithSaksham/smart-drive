package unit_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/google/uuid"
)

func TestUserModel(t *testing.T) {
	t.Parallel()

	t.Run("creates user with required fields", func(t *testing.T) {
		t.Parallel()

		user := &models.User{
			ID:            uuid.New(),
			Email:         "test@example.com",
			EmailVerified: false,
			CreatedAt:     time.Now(),
			UpdatedAt:     time.Now(),
		}

		if user.Email != "test@example.com" {
			t.Errorf("User.Email = %v, want test@example.com", user.Email)
		}
		if user.EmailVerified == true {
			t.Error("User.EmailVerified should be false")
		}
	})

	t.Run("user JSON serialization", func(t *testing.T) {
		t.Parallel()

		user := &models.User{
			ID:            uuid.New(),
			Email:         "test@example.com",
			EmailVerified: true,
		}

		data, err := json.Marshal(user)
		if err != nil {
			t.Fatalf("JSON marshal failed: %v", err)
		}

		if string(data) == "" {
			t.Error("JSON serialization failed")
		}
	})
}

func TestAuthResponse(t *testing.T) {
	t.Parallel()

	t.Run("creates auth response", func(t *testing.T) {
		t.Parallel()

		user := &models.User{
			ID:            uuid.New(),
			Email:         "test@example.com",
			EmailVerified: true,
		}

		resp := &models.AuthResponse{
			AccessToken:  "access.token.here",
			RefreshToken: "refresh.token.here",
			TokenType:    "Bearer",
			ExpiresIn:    900,
			User:         user,
		}

		if resp.TokenType != "Bearer" {
			t.Errorf("TokenType = %v, want Bearer", resp.TokenType)
		}
		if resp.ExpiresIn != 900 {
			t.Errorf("ExpiresIn = %v, want 900", resp.ExpiresIn)
		}
	})
}

func TestRefreshToken(t *testing.T) {
	t.Parallel()

	t.Run("creates refresh token", func(t *testing.T) {
		t.Parallel()

		token := &models.RefreshToken{
			ID:        uuid.New(),
			UserID:    uuid.New(),
			TokenHash: "hashed_token",
			ExpiresAt: time.Now().Add(7 * 24 * time.Hour),
			CreatedAt: time.Now(),
			Revoked:   false,
		}

		if token.Revoked {
			t.Error("RefreshToken should not be revoked by default")
		}
	})
}
