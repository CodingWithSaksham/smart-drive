package integration_test

import (
	"context"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"github.com/google/uuid"
)

// TestLogoutRevokesTokensItCannotRead pins the parse-failure half of Logout's
// contract: the refresh token is revoked by its stored hash, and a token the
// service cannot parse still names no user — but it has still been revoked.
//
// The distinction the table draws is the one that matters at the edge of the
// route. /logout is not behind RequireAuth precisely so that a client holding
// a token this service can no longer make sense of — an older format, a clock
// that moved, a token minted by a previous deploy — can still end its session.
// Returning an error for those would turn a successful revoke into a 4xx and
// strand exactly the clients that came to log out.
//
// Each row seeds the store with the string it logs out with, because the only
// way past the revoke is for a matching row to exist: a hash that is not in the
// table is the already-revoked case, which is a different contract with its own
// test above.
func TestLogoutRevokesTokensItCannotRead(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	auth := registerAndVerify(t, env, "logout-tokens@example.com", "securepass1")
	userID := auth.User.ID

	// A refresh token that parses and whose signature is good, but whose exp is
	// in the past. GenerateRefreshToken reads the expiry off the service, so a
	// negative one mints the past token this row needs without a clock to move.
	expiringJWT, err := service.NewJWTService(&config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: -time.Minute,
			Issuer:             "auth-service",
			Audience:           "smartdrive",
		},
	})
	if err != nil {
		t.Fatalf("init JWT service: %v", err)
	}
	expiredRefreshToken, err := expiringJWT.GenerateRefreshToken(auth.User)
	if err != nil {
		t.Fatalf("mint expired refresh token: %v", err)
	}

	for _, tc := range []struct {
		name string
		// token is what the request body carries.
		token string
		// seeded is false for the token verify-otp already stored.
		seeded bool
		// want is the id Logout must report: the user for a readable token,
		// uuid.Nil for one that parses into nothing.
		want uuid.UUID
	}{
		{
			name:   "a string that is not a JWT at all",
			token:  "not-a-jwt-and-never-was",
			seeded: true,
			want:   uuid.Nil,
		},
		{
			name:   "a valid access token, which is the wrong type",
			token:  auth.AccessToken,
			seeded: true,
			want:   uuid.Nil,
		},
		{
			name:   "an expired refresh token, whose signature is still good",
			token:  expiredRefreshToken,
			seeded: true,
			want:   uuid.Nil,
		},
		{
			// The control. Without it the three rows above are satisfied by a
			// Logout that ignores its argument and returns uuid.Nil for
			// everything, which is the opposite of the contract.
			name:  "a live refresh token, which names its user",
			token: auth.RefreshToken,
			want:  userID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash := utils.HashToken(tc.token)

			if tc.seeded {
				seedToken(t, env, tc.token, userID)
			}

			got, err := env.authSvc.Logout(ctx, tc.token)
			if err != nil {
				t.Fatalf("Logout(%s) = %v, want no error — a parse failure must not fail the logout", tc.name, err)
			}
			if got != tc.want {
				t.Errorf("Logout(%s) reported user %s, want %s", tc.name, got, tc.want)
			}

			var stored models.RefreshToken
			if err := env.db.Where("token_hash = ?", hash).First(&stored).Error; err != nil {
				t.Fatalf("no row for the token: %v", err)
			}
			if !stored.Revoked {
				t.Error("the token is still usable: a logout that cannot read the token must still revoke it")
			}
		})
	}
}

// seedToken stores a refresh token row the way a login would, so the logout has
// something to revoke. The hash is what the service looks up; the string itself
// is never recoverable from the row.
func seedToken(t *testing.T, env *testEnv, token string, userID uuid.UUID) {
	t.Helper()

	row := &models.RefreshToken{
		ID:        uuid.New(),
		UserID:    userID,
		TokenHash: utils.HashToken(token),
		ExpiresAt: time.Now().Add(time.Hour),
		CreatedAt: time.Now(),
	}
	if err := env.db.Create(row).Error; err != nil {
		t.Fatalf("seed refresh token: %v", err)
	}
}
