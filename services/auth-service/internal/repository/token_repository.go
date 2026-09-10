package repository

import (
	"errors"
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// ErrTokenNotFound is returned when no matching refresh token exists.
var ErrTokenNotFound = errors.New("token not found")

type TokenRepository struct {
	db *gorm.DB
}

func NewTokenRepository(db *gorm.DB) *TokenRepository {
	return &TokenRepository{db: db}
}

/*
Create persists a new refresh token record.

Args:

	token (*models.RefreshToken): Populated token object to store.

Returns:

	error: Database error on failure.
*/
func (r *TokenRepository) Create(token *models.RefreshToken) error {
	if err := r.db.Create(token).Error; err != nil {
		return fmt.Errorf("failed to create refresh token: %w", err)
	}
	return nil
}

/*
FindByTokenHash fetches the active (non-revoked) refresh token matching the given hash.

Args:

	tokenHash (string): SHA-256 hex hash of the raw refresh token.

Returns:

	*models.RefreshToken: The matching token record.
	error: ErrTokenNotFound if absent or revoked, wrapped db error otherwise.
*/
func (r *TokenRepository) FindByTokenHash(tokenHash string) (*models.RefreshToken, error) {
	var token models.RefreshToken
	err := r.db.Where("token_hash = ? AND revoked = ?", tokenHash, false).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTokenNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to find refresh token: %w", err)
	}
	return &token, nil
}

/*
Revoke marks the token with the given hash as revoked.

Args:

	tokenHash (string): SHA-256 hex hash of the refresh token to revoke.

Returns:

	error: ErrTokenNotFound when no rows are updated, wrapped db error otherwise.
*/
func (r *TokenRepository) Revoke(tokenHash string) error {
	result := r.db.Model(&models.RefreshToken{}).
		Where("token_hash = ? AND revoked = ?", tokenHash, false).
		Update("revoked", true)

	if result.Error != nil {
		return fmt.Errorf("failed to revoke token: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrTokenNotFound
	}
	return nil
}

/*
RevokeAllForUser marks every active refresh token belonging to the user as revoked.

Args:

	userID (uuid.UUID): The user whose tokens should all be revoked.

Returns:

	error: Wrapped database error on failure.
*/
func (r *TokenRepository) RevokeAllForUser(userID uuid.UUID) error {
	err := r.db.Model(&models.RefreshToken{}).
		Where("user_id = ? AND revoked = ?", userID, false).
		Update("revoked", true).Error
	if err != nil {
		return fmt.Errorf("failed to revoke all tokens for user: %w", err)
	}
	return nil
}

/*
DeleteExpired removes all tokens whose expiry has passed.

Returns:

	int64: Number of rows deleted.
	error: Wrapped database error on failure.
*/
func (r *TokenRepository) DeleteExpired() (int64, error) {
	result := r.db.Where("expires_at < NOW()").Delete(&models.RefreshToken{})
	if result.Error != nil {
		return 0, fmt.Errorf("failed to delete expired tokens: %w", result.Error)
	}
	return result.RowsAffected, nil
}
