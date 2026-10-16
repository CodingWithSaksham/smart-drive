package models

import (
	"time"

	"github.com/google/uuid"
)

type User struct {
	ID            uuid.UUID `json:"id"                       gorm:"type:uuid;primaryKey"`
	Email         string    `json:"email"                    gorm:"uniqueIndex;not null"`
	PasswordHash  *string   `json:"-"                        gorm:"type:text"`
	EmailVerified bool      `json:"email_verified"           gorm:"default:false"`
	OAuthProvider *string   `json:"oauth_provider,omitempty" gorm:"type:varchar(50)"`
	OAuthID       *string   `json:"oauth_id,omitempty"       gorm:"type:varchar(255)"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// TableName overrides the default GORM table name.
func (User) TableName() string { return "users" }

type RefreshToken struct {
	ID        uuid.UUID `json:"id"         gorm:"type:uuid;primaryKey"`
	UserID    uuid.UUID `json:"user_id"    gorm:"type:uuid;not null;index"`
	TokenHash string    `json:"-"          gorm:"type:text;not null;index"`
	ExpiresAt time.Time `json:"expires_at" gorm:"not null"`
	CreatedAt time.Time `json:"created_at"`
	Revoked   bool      `json:"revoked"    gorm:"default:false"`
	User      *User     `json:"-"          gorm:"foreignKey:UserID;references:ID;constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
}

// TableName overrides the default GORM table name.
func (RefreshToken) TableName() string { return "refresh_tokens" }

type RegisterRequest struct {
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required,min=8"`
}

type VerifyOTPRequest struct {
	Email string `json:"email" validate:"required,email"`
	OTP   string `json:"otp" validate:"required,len=6"`
}

type ResendOTPRequest struct {
	Email string `json:"email" validate:"required,email"`
}

type LoginRequest struct {
	Email    string `json:"email" validate:"required,email"`
	Password string `json:"password" validate:"required"`
}

type RefreshTokenRequest struct {
	RefreshToken string `json:"refresh_token" validate:"required"`
}

// OAuthExchangeRequest carries the single-use code handed to the frontend in
// the OAuth callback redirect, to be traded for the tokens it stands for.
type OAuthExchangeRequest struct {
	Code string `json:"code" validate:"required"`
}

type AuthResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	User         *User  `json:"user"`
}

type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}
