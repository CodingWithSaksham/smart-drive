package repository

import (
	"errors"
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrUserNotFound is returned by repository methods when no matching user exists.
var ErrUserNotFound = errors.New("user not found")

type UserRepository struct {
	db *gorm.DB
}

func NewUserRepository(db *gorm.DB) *UserRepository {
	return &UserRepository{db: db}
}

/*
Create a new user record.

Args:

	user (*models.User): Populated user object to persist.

Returns:

	error: Database constraint or connection error on failure.
*/
func (r *UserRepository) Create(user *models.User) error {
	if err := r.db.Create(user).Error; err != nil {
		return fmt.Errorf("failed to create user: %w", err)
	}
	return nil
}

/*
FindByEmail fetches a user by their unique email address.

Args:

	email (string): The user's email address.

Returns:

	*models.User: Matching user record.
	error: ErrUserNotFound if absent, or a wrapped database error.
*/
func (r *UserRepository) FindByEmail(email string) (*models.User, error) {
	var user models.User
	err := r.db.Where("email = ?", email).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find user by email: %w", err)
	}
	return &user, nil
}

/*
FindByID fetches a user by their primary key UUID.

Args:

	id (uuid.UUID): The user's UUID.

Returns:

	*models.User: Matching user record.
	error: ErrUserNotFound if absent, or a wrapped database error.
*/
func (r *UserRepository) FindByID(id uuid.UUID) (*models.User, error) {
	var user models.User
	err := r.db.First(&user, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find user by id: %w", err)
	}
	return &user, nil
}

/*
FindByOAuth fetches a user by their OAuth provider and provider-assigned ID.

Args:

	provider (string): OAuth provider name (e.g. "google").
	oauthID  (string): The user's ID within that provider.

Returns:

	*models.User: Matching user record.
	error: ErrUserNotFound if absent, or a wrapped database error.
*/
func (r *UserRepository) FindByOAuth(provider, oauthID string) (*models.User, error) {
	var user models.User
	// The column names are the ones AutoMigrate derives from the model's field
	// names, not the ones the JSON tags carry: OAuthProvider/OAuthID become
	// o_auth_provider/o_auth_id under GORM's naming strategy. Naming them
	// anything else finds no column and no account.
	err := r.db.Where("o_auth_provider = ? AND o_auth_id = ?", provider, oauthID).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrUserNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find user by oauth: %w", err)
	}
	return &user, nil
}

/*
UpdateEmailVerified sets the email_verified flag for the user with the given email.

Args:

	email    (string): The user's email address.
	verified (bool):   The new verification status.

Returns:

	error: ErrUserNotFound when no rows are updated, or a wrapped database error.
*/
func (r *UserRepository) UpdateEmailVerified(email string, verified bool) error {
	result := r.db.Model(&models.User{}).
		Where("email = ?", email).
		Update("email_verified", verified)

	if result.Error != nil {
		return fmt.Errorf("failed to update email verified: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrUserNotFound
	}
	return nil
}
