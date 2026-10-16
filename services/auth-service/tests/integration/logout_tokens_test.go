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
	"gorm.io/gorm/clause"
)

// TestLogoutRevokesTokensItCannotRead pins the parse-failure half of Logout's
// contract: the refresh token is revoked by its stored hash, and the caller is
// told who to evict even when the token itself is unreadable.
//
// The distinction the table draws is the one that matters at the edge of the
// route. /logout is not behind RequireAuth precisely so that a client holding
// a token this service can no longer make sense of — an older format, a clock
// that moved, a token minted by a previous deploy — can still end its session.
// Returning an error for those would turn a successful revoke into a 4xx and
// strand exactly the clients that came to log out.
//
// The id therefore comes from the row the revoke updated, not from the token:
// a token that cannot be parsed still names its owner in the database, and a
// second parse is exactly the thing that leaves the cached profile behind for
// these rows. The last row is the control for that — a token whose row names
// somebody else, which only a service reading the row can get right.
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

	// The row's owner, which is not the token's: nothing checks the two against
	// each other, so a logout that reported the token's user would be believed.
	strangerID := uuid.New()

	for _, tc := range []struct {
		name string
		// token is what the request body carries.
		token string
		// seeded is false for the token verify-otp already stored.
		seeded bool
		// owner is the user the seeded row belongs to, and so the id Logout
		// must report. The zero value means the token's own owner.
		owner uuid.UUID
		// want is the id Logout must report.
		want uuid.UUID
	}{
		{
			name:   "a string that is not a JWT at all",
			token:  "not-a-jwt-and-never-was",
			seeded: true,
			want:   userID,
		},
		{
			name:   "a valid access token, which is the wrong type",
			token:  auth.AccessToken,
			seeded: true,
			want:   userID,
		},
		{
			// The token a validator change leaves behind: the signature is good
			// and the claim set is the one this service mints, but exp has passed.
			name:   "an expired refresh token, whose signature is still good",
			token:  mintRefreshToken(t, auth.User, -time.Minute),
			seeded: true,
			want:   userID,
		},
		{
			// The control for the rows above: a token that parses cleanly and
			// whose row belongs to a different user. A logout that read the
			// user out of the token would report auth.User here.
			name:   "a readable refresh token whose row names somebody else",
			token:  mintRefreshToken(t, auth.User, time.Hour),
			seeded: true,
			owner:  strangerID,
			want:   strangerID,
		},
		{
			// The other control. Without it the rows above are satisfied by a
			// Logout that ignores its argument and returns the same id for
			// everything, which is the opposite of the contract.
			name:  "a live refresh token, which names its user",
			token: auth.RefreshToken,
			want:  userID,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hash := utils.HashToken(tc.token)

			if tc.seeded {
				owner := tc.owner
				if owner == uuid.Nil {
					owner = userID
				}
				seedToken(t, env, tc.token, owner)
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

// mintRefreshToken signs a refresh token with the committed fixture key and the
// configured issuer and audience — a token this service would accept, if the
// lifetime it is given has not passed. A negative expiry mints the token a
// validator change leaves behind, without a clock to move.
func mintRefreshToken(t *testing.T, user *models.User, expiry time.Duration) string {
	t.Helper()

	jwtSvc, err := service.NewJWTService(&config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: expiry,
			Issuer:             "auth-service",
			Audience:           "smartdrive",
		},
	})
	if err != nil {
		t.Fatalf("init JWT service: %v", err)
	}

	token, err := jwtSvc.GenerateRefreshToken(user)
	if err != nil {
		t.Fatalf("mint refresh token: %v", err)
	}
	return token
}

// seedUser stores an account with this id unless the table already holds one.
// The seeded rows in this package are fixtures for their tokens rather than for
// an account, but refresh_tokens.user_id carries the foreign key
// models.RefreshToken declares — OnDelete:CASCADE — so a token row cannot name
// an account that does not exist, and the fixture has to bring one.
//
// The address is derived from the id, so two seeds for one user are the same row
// and no test has to invent an email; OnConflict keeps a second call from
// tripping the unique index instead.
func seedUser(t *testing.T, env *testEnv, id uuid.UUID) {
	t.Helper()

	user := &models.User{
		ID:        id,
		Email:     id.String() + "@seed.invalid",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if err := env.db.Clauses(clause.OnConflict{DoNothing: true}).Create(user).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}
}

// seedToken stores a refresh token row the way a login would, so the logout has
// something to revoke, along with the account it belongs to. The hash is what
// the service looks up; the string itself is never recoverable from the row.
func seedToken(t *testing.T, env *testEnv, token string, userID uuid.UUID) {
	t.Helper()

	seedUser(t, env, userID)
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
