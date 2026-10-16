package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// googleUserInfoPath is the userinfo endpoint, relative to the API base URL.
	// It answers with exactly the fields GoogleUserInfo declares.
	googleUserInfoPath = "/userinfo/v2/me"
	// googleUserInfoBaseURL is the base URL of Google's userinfo API in production.
	googleUserInfoBaseURL = "https://www.googleapis.com"
	// oauthHTTPTimeout bounds the userinfo call so a stalled Google cannot pin
	// the request goroutine indefinitely.
	oauthHTTPTimeout = 10 * time.Second
)

type OAuthService struct {
	googleConfig *oauth2.Config

	// userInfoBasePath overrides the base URL of the Google userinfo API.
	// Empty means the production default (https://www.googleapis.com).
	userInfoBasePath string

	httpClient *http.Client
}

// OAuthOption customizes an OAuthService at construction time.
type OAuthOption func(*OAuthService)

/*
WithGoogleOAuth overrides the endpoints the service talks to.

Production builds the client config from application config and uses Google's
own endpoints. Tests use this to point both the token exchange and the
userinfo lookup at a stub server instead of the network.

Args:

	googleConfig (*oauth2.Config): OAuth2 client config, including the token endpoint
	userInfoBasePath (string): Base URL of the userinfo API, empty for Google's default

Returns:

	OAuthOption: Option to pass to NewOAuthService
*/
func WithGoogleOAuth(googleConfig *oauth2.Config, userInfoBasePath string) OAuthOption {
	return func(s *OAuthService) {
		s.googleConfig = googleConfig
		s.userInfoBasePath = userInfoBasePath
	}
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
	opts (...OAuthOption): Optional overrides, used by tests

Returns:

	*OAuthService: Initialized OAuth service
*/
func NewOAuthService(cfg *config.Config, opts ...OAuthOption) *OAuthService {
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

	s := &OAuthService{
		googleConfig: googleConfig,
		httpClient:   &http.Client{Timeout: oauthHTTPTimeout},
	}

	for _, opt := range opts {
		opt(s)
	}

	return s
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

	basePath := s.userInfoBasePath
	if basePath == "" {
		basePath = googleUserInfoBaseURL
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(basePath, "/")+googleUserInfoPath, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get user info: %w", err)
	}
	req.Header.Set("Authorization", token.Type()+" "+token.AccessToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get user info: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get user info: unexpected status %d", resp.StatusCode)
	}

	var userInfo GoogleUserInfo
	if err := json.NewDecoder(resp.Body).Decode(&userInfo); err != nil {
		return nil, fmt.Errorf("failed to get user info: %w", err)
	}

	return &userInfo, nil
}
