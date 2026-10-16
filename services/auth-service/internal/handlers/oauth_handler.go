package handlers

import (
	"net/url"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"

	"github.com/gofiber/fiber/v3"
)

const (
	// oauthBindingCookie carries the secret an exchange code is bound to. It is
	// HttpOnly so page scripts cannot read it, and never appears in a URL.
	oauthBindingCookie = "oauth_binding"
	// oauthBindingCookieMaxAge mirrors the exchange code TTL in the service.
	oauthBindingCookieMaxAge = 60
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

GET /api/auth/v1/oauth/google

Returns:

	303: Redirect to Google's authorization page with CSRF state cookie set.
*/
func (h *OAuthHandler) GoogleAuth(c fiber.Ctx) error {
	// Google echoes this back and the callback only proceeds when the echo
	// matches the cookie. A state that came from a failed or short read is a
	// CSRF control that is not there, so the flow stops here instead of
	// continuing with a weaker one.
	state, err := utils.GenerateSecureToken()
	if err != nil {
		return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/error?reason=oauth_failed")
	}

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

GET /api/auth/v1/oauth/google/callback?code=...&state=...

On success the frontend is handed a short-lived, single-use code which it trades
for tokens via POST /api/auth/v1/oauth/exchange. Tokens are never placed in the
URL, so they cannot leak through browser history, Referer headers, or access
logs.

Returns:

	303: Redirect to frontend with a single-use exchange code on success.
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

	// The code travels in a URL, so bind it to a secret delivered separately:
	// an HttpOnly cookie the page cannot read and a URL cannot leak. A stolen
	// code is then useless without also holding that cookie.
	binding, err := utils.GenerateSecureToken()
	if err != nil {
		return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/error?reason=oauth_failed")
	}

	exchangeCode, err := h.authService.CreateOAuthExchangeCode(c.Context(), authResp, binding)
	if err != nil {
		return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/error?reason=oauth_failed")
	}

	c.Cookie(&fiber.Cookie{
		Name:     oauthBindingCookie,
		Value:    binding,
		HTTPOnly: true,
		Secure:   h.cfg.Server.Env == "production",
		SameSite: fiber.CookieSameSiteLaxMode,
		MaxAge:   oauthBindingCookieMaxAge,
	})

	return c.Redirect().To(h.cfg.App.FrontendURL + "/auth/callback?code=" + url.QueryEscape(exchangeCode))
}

/*
GoogleExchange trades the single-use code from the OAuth callback redirect for
the access and refresh tokens it stands for. Each code works exactly once, and
only for the browser that holds the binding cookie it was issued with.

The frontend must send credentials on this request (fetch with
credentials:"include"), or the binding cookie will not accompany it.

POST /api/auth/v1/oauth/exchange
Body: {"code":"..."}

Returns:

	200: Access + refresh tokens
	400: Missing or malformed request body
	401: Code unknown, expired, already used, or not bound to this browser
*/
func (h *OAuthHandler) GoogleExchange(c fiber.Ctx) error {
	var req models.OAuthExchangeRequest
	if err := c.Bind().JSON(&req); err != nil {
		return utils.ValidationError(c, "Invalid request body")
	}
	if req.Code == "" {
		return utils.ValidationError(c, "code is required")
	}

	authResp, err := h.authService.ExchangeOAuthCode(c.Context(), req.Code, c.Cookies(oauthBindingCookie))
	if err != nil {
		return utils.ErrorResponse(c, fiber.StatusUnauthorized, "invalid_code", "Invalid or expired code")
	}

	// Spent; drop it so a later flow cannot inherit it.
	c.Cookie(&fiber.Cookie{
		Name:   oauthBindingCookie,
		Value:  "",
		MaxAge: -1,
	})

	return utils.SuccessResponse(c, fiber.StatusOK, authResp)
}
