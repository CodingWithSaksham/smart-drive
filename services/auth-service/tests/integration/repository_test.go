package integration_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"github.com/google/uuid"
)

// TestRevokeAllForUser covers the API issues #56 and #63 are expected to call.
// It has no callers today, which is exactly why it is tested here rather than
// left to a caller to validate: the statement is one WHERE clause away from
// revoking every session in the table, and there is no caller to notice.
func TestRevokeAllForUser(t *testing.T) {
	env := newTestEnv(t)
	tokens := repository.NewTokenRepository(env.db)

	victim, bystander := uuid.New(), uuid.New()
	live := func(userID uuid.UUID) string {
		t.Helper()
		token := "token-" + uuid.NewString()
		seedToken(t, env, token, userID)
		return token
	}
	victimFirst, victimSecond := live(victim), live(victim)
	bystanderToken := live(bystander)

	// One of the victim's tokens is already dead. Revoking the user must not
	// un-revoke it, and must not count it as work done.
	alreadyRevoked := live(victim)
	if err := env.db.Model(&models.RefreshToken{}).
		Where("token_hash = ?", utils.HashToken(alreadyRevoked)).
		Update("revoked", true).Error; err != nil {
		t.Fatalf("pre-revoke: %v", err)
	}

	if err := tokens.RevokeAllForUser(victim); err != nil {
		t.Fatalf("RevokeAllForUser: %v", err)
	}

	for _, token := range []string{victimFirst, victimSecond, alreadyRevoked} {
		if stored, err := tokens.FindByTokenHash(utils.HashToken(token)); err == nil {
			t.Errorf("token %s is still live after RevokeAllForUser: %+v", token, stored)
		} else if !errors.Is(err, repository.ErrTokenNotFound) {
			t.Errorf("FindByTokenHash(%s) error = %v, want ErrTokenNotFound", token, err)
		}
	}

	// The assertion the statement exists for. A WHERE clause that lost its
	// user_id — or a stray Update with no scope — logs everybody out, and a
	// test that only checked the victim's tokens would not see it.
	if _, err := tokens.FindByTokenHash(utils.HashToken(bystanderToken)); err != nil {
		t.Errorf("another user's token was revoked too: %v", err)
	}

	// A user with nothing to revoke is not an error; the caller has no way to
	// tell "already gone" from "never had one", and neither is a failure.
	if err := tokens.RevokeAllForUser(uuid.New()); err != nil {
		t.Errorf("RevokeAllForUser(no tokens) error = %v, want nil", err)
	}
}

// TestDeleteExpired covers the other callerless method #56 and #63 will want.
// The two things worth pinning are the ones a hand-rolled DELETE gets wrong:
// that the boundary is the expiry and not the revocation, and that the live
// tokens survive it.
func TestDeleteExpired(t *testing.T) {
	env := newTestEnv(t)
	tokens := repository.NewTokenRepository(env.db)

	user := uuid.New()
	seed := func(expiresAt time.Time, revoked bool) string {
		t.Helper()
		token := "token-" + uuid.NewString()
		seedToken(t, env, token, user)
		if err := env.db.Model(&models.RefreshToken{}).
			Where("token_hash = ?", utils.HashToken(token)).
			Updates(map[string]any{"expires_at": expiresAt, "revoked": revoked}).Error; err != nil {
			t.Fatalf("age the token: %v", err)
		}
		return token
	}

	longGone := seed(time.Now().Add(-48*time.Hour), false)
	// Expired and already revoked: it is swept for the same reason, and a
	// sweep that filtered on revoked would leave it accumulating forever.
	expiredAndRevoked := seed(time.Now().Add(-time.Hour), true)
	liveToken := seed(time.Now().Add(time.Hour), false)

	deleted, err := tokens.DeleteExpired()
	if err != nil {
		t.Fatalf("DeleteExpired: %v", err)
	}
	if deleted != 2 {
		t.Errorf("DeleteExpired() deleted %d rows, want the 2 that had expired", deleted)
	}

	for _, token := range []string{longGone, expiredAndRevoked} {
		var count int64
		if err := env.db.Model(&models.RefreshToken{}).
			Where("token_hash = ?", utils.HashToken(token)).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", token, err)
		}
		if count != 0 {
			t.Errorf("expired token %s survived DeleteExpired", token)
		}
	}

	if _, err := tokens.FindByTokenHash(utils.HashToken(liveToken)); err != nil {
		t.Errorf("a live token was deleted along with the expired ones: %v", err)
	}
}

// TestFindByIDUnknownUser pins the sentinel the middleware keys its 401 on.
// RequireAuth turns ErrUserNotFound into "User not found" and any other error
// into the same 401 — so what is asserted here is not the 401 but that the
// repository reports absence as absence rather than as an infrastructure
// failure.
func TestFindByIDUnknownUser(t *testing.T) {
	env := newTestEnv(t)
	users := repository.NewUserRepository(env.db)

	user, err := users.FindByID(uuid.New())
	if !errors.Is(err, repository.ErrUserNotFound) {
		t.Fatalf("FindByID(unknown) error = %v, want ErrUserNotFound", err)
	}
	if user != nil {
		t.Errorf("FindByID(unknown) returned a user: %+v", user)
	}

	// UpdateEmailVerified has no such lookup: it reports absence only as zero
	// rows affected, which is the one place a caller could mistake "no such
	// user" for "done".
	if err := users.UpdateEmailVerified("nobody@example.com", true); !errors.Is(err, repository.ErrUserNotFound) {
		t.Errorf("UpdateEmailVerified(unknown) error = %v, want ErrUserNotFound", err)
	}
}

// TestRepositoriesReportDatabaseFailuresAsErrors drives every method against a
// pool that has been closed. Both repositories have a not-found sentinel, and
// the failure this guards against is a query error being reported as one of
// them — a database outage answering "user not found", which every caller
// renders as a 401 and an operator reads as nobody logging in.
func TestRepositoriesReportDatabaseFailuresAsErrors(t *testing.T) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		t.Skip("DATABASE_URL is not set — run via the auth-test compose service")
	}

	db, err := database.NewPostgresDB(databaseURL)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("underlying pool: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close pool: %v", err)
	}

	users := repository.NewUserRepository(db)
	tokens := repository.NewTokenRepository(db)
	id := uuid.New()

	for _, tc := range []struct {
		name string
		err  error
		want error
	}{
		{"UserRepository.Create", users.Create(&models.User{ID: id, Email: "closed@example.com"}), repository.ErrUserNotFound},
		{"UserRepository.FindByEmail", errOf(users.FindByEmail("closed@example.com")), repository.ErrUserNotFound},
		{"UserRepository.FindByID", errOf(users.FindByID(id)), repository.ErrUserNotFound},
		{"UserRepository.FindByOAuth", errOf(users.FindByOAuth("google", "x")), repository.ErrUserNotFound},
		{"UserRepository.UpdateEmailVerified", users.UpdateEmailVerified("closed@example.com", true), repository.ErrUserNotFound},
		{"TokenRepository.Create", tokens.Create(&models.RefreshToken{ID: id, UserID: id}), repository.ErrTokenNotFound},
		{"TokenRepository.FindByTokenHash", errOf(tokens.FindByTokenHash("closed")), repository.ErrTokenNotFound},
		{"TokenRepository.Revoke", errOf(tokens.Revoke("closed")), repository.ErrTokenNotFound},
		{"TokenRepository.RevokeAllForUser", tokens.RevokeAllForUser(id), repository.ErrTokenNotFound},
		{"TokenRepository.DeleteExpired", errOf(tokens.DeleteExpired()), repository.ErrTokenNotFound},
	} {
		if tc.err == nil {
			t.Errorf("%s against a closed pool returned no error", tc.name)
			continue
		}
		if errors.Is(tc.err, tc.want) {
			t.Errorf("%s reported %v, which callers read as a missing row rather than as an outage", tc.name, tc.want)
		}
	}

	// The same rule one layer up, where the sentinel is an API answer rather
	// than an internal one. Logout maps ErrTokenNotFound to "already revoked",
	// which the handler renders as a 401; an outage reported that way tells
	// every client their session was already dead instead of that the service
	// is down.
	jwtService, err := service.NewJWTService(&config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath: "../fixtures/rsa/private.pem",
			PublicKeyPath:  "../fixtures/rsa/public.pem",
			Issuer:         "auth-service",
			Audience:       "smartdrive",
		},
	})
	if err != nil {
		t.Fatalf("init JWT service: %v", err)
	}
	authService := service.NewAuthService(users, tokens, jwtService, nil, nil, nil)

	if _, err := authService.Logout(context.Background(), "any-token"); err == nil {
		t.Error("Logout() against a closed pool reported success")
	} else if errors.Is(err, service.ErrRefreshTokenAlreadyRevoked) {
		t.Errorf("Logout() reported %v, which the handler renders as a 401 rather than as an outage", err)
	}
}

// errOf drops the value from a (T, error) pair, so the table above can hold
// every method's result in one field.
func errOf[T any](_ T, err error) error { return err }
