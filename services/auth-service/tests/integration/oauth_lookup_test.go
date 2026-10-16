// Regression test for the Google sign-in lookup, against a real database.
//
// FindByOAuth is the first call GoogleOAuthLogin makes and the only place in the
// repository layer that names a column by hand. The names it used were
// oauth_provider and oauth_id; the schema AutoMigrate built back then derived
// o_auth_provider and o_auth_id from User.OAuthProvider and User.OAuthID, so the
// lookup failed with SQLSTATE 42703 on any database this service migrates for
// itself — new Google accounts were never created and existing ones could not
// sign in. models.User pins both names with `column:` tags now, so the schema
// and the lookup agree by construction, and this test is what holds them there.
//
// It is asserted against the schema rather than against the string: the test
// creates the row through GORM, reads it back through the repository, and so
// fails if either side of that pair moves away from the other.
//
// No top-level t.Parallel(), for the reason the rest of this package documents:
// newTestEnv truncates users and refresh_tokens on every call.
package integration_test

import (
	"errors"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"

	"github.com/google/uuid"
)

func TestFindByOAuthFindsAnAccountAutoMigrateCreated(t *testing.T) {
	env := newTestEnv(t)

	// The row a Google sign-in leaves behind: the provider's id and the
	// provider's name, written the way the OAuth login path writes them.
	provider, providerID := "google", "google-lookup-1"
	user := &models.User{
		ID:            uuid.New(),
		Email:         "oauth-lookup@example.com",
		EmailVerified: true,
		OAuthProvider: &provider,
		OAuthID:       &providerID,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if err := env.db.Create(user).Error; err != nil {
		t.Fatalf("create the OAuth account: %v", err)
	}

	repo := repository.NewUserRepository(env.db)

	found, err := repo.FindByOAuth(provider, providerID)
	if err != nil {
		t.Fatalf("FindByOAuth(%q, %q): %v", provider, providerID, err)
	}
	if found.ID != user.ID {
		t.Errorf("FindByOAuth returned the account %s, want %s", found.ID, user.ID)
	}

	// A lookup that matches nothing is a miss, not a database error: the login
	// path depends on being able to tell the two apart.
	if _, err := repo.FindByOAuth(provider, "never-registered"); !errors.Is(err, repository.ErrUserNotFound) {
		t.Errorf("FindByOAuth with an unknown provider id: error = %v, want ErrUserNotFound", err)
	}
}
