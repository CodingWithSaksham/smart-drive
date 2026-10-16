package models

import (
	"time"

	"github.com/google/uuid"
)

// The two roles. They are the two values of a single column and a single claim,
// and nothing in the system reads a role as anything else.
const (
	// RoleUser is what every account is until an operator says otherwise: the
	// column's default, and what the generator writes for any other value.
	RoleUser = "user"
	// RoleAdmin is the administrator bit a downstream service reads off the
	// token. Inside this service it grants nothing extra.
	RoleAdmin = "admin"
)

type User struct {
	ID            uuid.UUID `json:"id"                       gorm:"type:uuid;primaryKey"`
	Email         string    `json:"email"                    gorm:"uniqueIndex;not null"`
	PasswordHash  *string   `json:"-"                        gorm:"type:text"`
	EmailVerified bool      `json:"email_verified"           gorm:"default:false"`
	// Role is constrained at the schema level as well as in the generator: a
	// value outside the two roles is a typo in an operator's statement, and the
	// database is the only place that can refuse it before it becomes a role
	// every service has to interpret.
	Role string `json:"role"                     gorm:"type:varchar(16);not null;default:user;check:role IN ('user','admin')"`
	// The names are pinned because GORM's naming strategy would split
	// OAuthProvider into o_auth_provider — a name the JSON contract, the
	// repository lookup and every reader of the table disagree with.
	OAuthProvider *string   `json:"oauth_provider,omitempty" gorm:"column:oauth_provider;type:varchar(50)"`
	OAuthID       *string   `json:"oauth_id,omitempty"       gorm:"column:oauth_id;type:varchar(255)"`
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
