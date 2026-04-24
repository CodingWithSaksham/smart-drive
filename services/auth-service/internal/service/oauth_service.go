package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

type OAuthService struct {
	googleConfig *oauth2.Config
}

type GoogleUserInfo struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	VerifiedEmail bool   `json:"verified_email"`
	Name          string `json:"name"`
	Picture       string `json:"picture"`
}

/*
Create new OAuth service

Args:

	cfg (*config.Config): Application configuration

Returns:

	*OAuthService: Initialized OAuth service
*/
func NewOAuthService(cfg *config.Config) *OAuthService {
	googleConfig := &oauth2.Config{
		ClientID:     cfg.OAuth.GoogleClientID,
		ClientSecret: cfg.OAuth.GoogleClientSecret,
		RedirectURL:  cfg.OAuth.GoogleRedirectURL,
		Scopes: []string{
			"https://www.googleapis.com/auth/userinfo.email",
			"https://www.googleapis.com/auth/userinfo.profile",
		},
		Endpoint: google.Endpoint,
	}

	return &OAuthService{
		googleConfig: googleConfig,
	}
}

/*
Get Google OAuth authorization URL

Args:

	state (string): CSRF protection state parameter

Returns:

	string: Google OAuth authorization URL
*/
func (s *OAuthService) GetGoogleAuthURL(state string) string {
	return s.googleConfig.AuthCodeURL(state, oauth2.AccessTypeOffline)
}

/*
Exchange Google OAuth code for user info

Args:

	ctx (context.Context): Request context
	code (string): OAuth authorization code

Returns:

	*GoogleUserInfo: User information from Google
	error: OAuth exchange or API error if failed
*/
func (s *OAuthService) ExchangeGoogleCode(ctx context.Context, code string) (*GoogleUserInfo, error) {
	token, err := s.googleConfig.Exchange(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("failed to exchange code: %w", err)
	}

	client := s.googleConfig.Client(ctx, token)
	resp, err := client.Get("https://www.googleapis.com/oauth2/v2/userinfo")
	if err != nil {
		return nil, fmt.Errorf("failed to get user info: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var userInfo GoogleUserInfo
	if err := json.Unmarshal(body, &userInfo); err != nil {
		return nil, fmt.Errorf("failed to unmarshal user info: %w", err)
	}

	return &userInfo, nil
}
