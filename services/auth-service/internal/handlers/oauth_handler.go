package handlers

import (
	"crypto/rand"
	"encoding/base64"
	"strconv"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"

	"github.com/gofiber/fiber/v3"
)

type OAuthHandler struct {
	authService  interfaces.AuthServiceInterface
	oauthService *service.OAuthService
	cfg          *config.Config
}

/*
NewOAuthHandler wires the OAuth handler to its dependencies.

Args:

	authService  (interfaces.AuthServiceInterface): Authentication service.
	oauthService (*service.OAuthService): Google OAuth helper.
	cfg          (*config.Config): Application configuration.

Returns:

	*OAuthHandler: Initialized OAuth handler.
*/
func NewOAuthHandler(authService interfaces.AuthServiceInterface, oauthService *service.OAuthService, cfg *config.Config) *OAuthHandler {
	return &OAuthHandler{
		authService:  authService,
		oauthService: oauthService,
		cfg:          cfg,
	}
}

/*
GoogleAuth initiates the Google OAuth 2.0 authorization flow.

GET /api/v1/auth/oauth/google

Returns:

	303: Redirect to Google's authorization page with CSRF state cookie set.
*/
func (h *OAuthHandler) GoogleAuth(c fiber.Ctx) error {
	state := generateState()

	c.Cookie(&fiber.Cookie{
		Name:     "oauth_state",
		Value:    state,
		HTTPOnly: true,
		Secure:   h.cfg.Server.Env == "production",
		SameSite: fiber.CookieSameSiteLaxMode,
		MaxAge:   300,
	})

	authURL := h.oauthService.GetGoogleAuthURL(state)
	return c.Redirect().To(authURL)
}

/*
GoogleCallback handles the redirect from Google after user authorization.

GET /api/v1/auth/oauth/google/callback?code=...&state=...

Returns:

	303: Redirect to frontend with access + refresh tokens in query params on success.
	303: Redirect to frontend error page on invalid state, missing code, or OAuth failure.
*/
func (h *OAuthHandler) GoogleCallback(c fiber.Ctx) error {
	code := c.Query("code")
	state := c.Query("state")

	storedState := c.Cookies("oauth_state")
	if state == "" || state != storedState {
		return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/error?reason=invalid_state")
	}

	c.Cookie(&fiber.Cookie{
		Name:   "oauth_state",
		Value:  "",
		MaxAge: -1,
	})

	if code == "" {
		return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/error?reason=no_code")
	}

	authResp, err := h.authService.GoogleOAuthLogin(c.Context(), code)
	if err != nil {
		return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/error?reason=oauth_failed")
	}

	redirectURL := h.cfg.App.FrontendURL + "/auth/callback" +
		"?access_token=" + authResp.AccessToken +
		"&refresh_token=" + authResp.RefreshToken +
		"&expires_in=" + strconv.FormatInt(authResp.ExpiresIn, 10)

	return c.Redirect().To(redirectURL)
}

func generateState() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.URLEncoding.EncodeToString(b)
}
