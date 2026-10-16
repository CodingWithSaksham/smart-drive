package repository

import (
	"errors"
	"fmt"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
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
Revoke marks the token with the given hash as revoked and reports whose it was.

The owner is read back from the row the update matched, in the same statement,
and not from the token text: a caller that has to parse the token to find out
who it belonged to cannot report an owner for the tokens its validator refuses —
an older format, an expired one — which are exactly the sessions a logout still
has to clean up after. A row that matched is a row with a user on it, so the
zero UUID is the no-row case.

Args:

	tokenHash (string): SHA-256 hex hash of the refresh token to revoke.

Returns:

	uuid.UUID: Owner of the revoked token, or uuid.Nil when no row was updated.
	error: ErrTokenNotFound when no rows are updated, wrapped db error otherwise.
*/
func (r *TokenRepository) Revoke(tokenHash string) (uuid.UUID, error) {
	var token models.RefreshToken

	err := r.db.Model(&token).
		Clauses(clause.Returning{Columns: []clause.Column{{Name: "user_id"}}}).
		Where("token_hash = ? AND revoked = ?", tokenHash, false).
		Update("revoked", true).Error
	if err != nil {
		return uuid.Nil, fmt.Errorf("failed to revoke token: %w", err)
	}
	if token.UserID == uuid.Nil {
		return uuid.Nil, ErrTokenNotFound
	}
	return token.UserID, nil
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
