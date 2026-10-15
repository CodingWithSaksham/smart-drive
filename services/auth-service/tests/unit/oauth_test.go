package unit_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// stubGoogle stands in for Google's two endpoints that ExchangeGoogleCode talks
// to: the OAuth2 token endpoint and the userinfo API. Tests override the
// response fields to drive each branch.
type stubGoogle struct {
	server *httptest.Server

	tokenStatus int
	tokenBody   string

	userinfoStatus int
	userinfoBody   string

	// Recorded by the userinfo handler.
	gotUserInfoPath string
	gotUserInfoAuth string
}

func newStubGoogle(t *testing.T) *stubGoogle {
	t.Helper()

	stub := &stubGoogle{
		tokenStatus:    http.StatusOK,
		tokenBody:      `{"access_token":"stub-token","token_type":"Bearer","expires_in":3600}`,
		userinfoStatus: http.StatusOK,
		userinfoBody:   `{"id":"google-123","email":"a@b.com","verified_email":true,"name":"Ada L","picture":"http://img/p.png"}`,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(stub.tokenStatus)
		_, _ = w.Write([]byte(stub.tokenBody))
	})
	mux.HandleFunc("/userinfo/v2/me", func(w http.ResponseWriter, r *http.Request) {
		stub.gotUserInfoPath = r.URL.Path
		stub.gotUserInfoAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(stub.userinfoStatus)
		_, _ = w.Write([]byte(stub.userinfoBody))
	})

	stub.server = httptest.NewServer(mux)
	t.Cleanup(stub.server.Close)

	return stub
}

// oauthService wires the service under test to this stub instead of Google.
func (s *stubGoogle) oauthService() *service.OAuthService {
	return service.NewOAuthService(&config.Config{}, service.WithGoogleOAuth(&oauth2.Config{
		ClientID:     "stub-client",
		ClientSecret: "stub-secret",
		RedirectURL:  "http://localhost/callback",
		Endpoint: oauth2.Endpoint{
			TokenURL:  s.server.URL + "/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}, s.server.URL))
}

func TestExchangeGoogleCode(t *testing.T) {
	t.Run("maps userinfo onto GoogleUserInfo", func(t *testing.T) {
		stub := newStubGoogle(t)

		info, err := stub.oauthService().ExchangeGoogleCode(context.Background(), "auth-code")
		require.NoError(t, err)

		assert.Equal(t, "google-123", info.ID)
		assert.Equal(t, "a@b.com", info.Email)
		assert.Equal(t, "Ada L", info.Name)
		assert.Equal(t, "http://img/p.png", info.Picture)
		assert.True(t, info.VerifiedEmail)
	})

	t.Run("calls the userinfo API with the exchanged access token", func(t *testing.T) {
		stub := newStubGoogle(t)

		_, err := stub.oauthService().ExchangeGoogleCode(context.Background(), "auth-code")
		require.NoError(t, err)

		assert.Equal(t, "/userinfo/v2/me", stub.gotUserInfoPath)
		assert.Equal(t, "Bearer stub-token", stub.gotUserInfoAuth)
	})

	t.Run("unverified email maps to false", func(t *testing.T) {
		stub := newStubGoogle(t)
		stub.userinfoBody = `{"id":"google-123","email":"a@b.com","verified_email":false}`

		info, err := stub.oauthService().ExchangeGoogleCode(context.Background(), "auth-code")
		require.NoError(t, err)

		assert.False(t, info.VerifiedEmail)
	})

	t.Run("absent verified_email maps to false", func(t *testing.T) {
		stub := newStubGoogle(t)
		stub.userinfoBody = `{"id":"google-123","email":"a@b.com"}`

		info, err := stub.oauthService().ExchangeGoogleCode(context.Background(), "auth-code")
		require.NoError(t, err)

		assert.False(t, info.VerifiedEmail)
	})

	t.Run("token exchange failure is wrapped and userinfo is skipped", func(t *testing.T) {
		stub := newStubGoogle(t)
		stub.tokenStatus = http.StatusBadRequest
		stub.tokenBody = `{"error":"invalid_grant"}`

		_, err := stub.oauthService().ExchangeGoogleCode(context.Background(), "bad-code")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to exchange code")
		assert.Empty(t, stub.gotUserInfoPath, "userinfo must not be called when the exchange fails")
	})

	t.Run("userinfo failure is wrapped", func(t *testing.T) {
		stub := newStubGoogle(t)
		stub.userinfoStatus = http.StatusUnauthorized
		stub.userinfoBody = `{"error":{"code":401,"message":"Invalid Credentials"}}`

		_, err := stub.oauthService().ExchangeGoogleCode(context.Background(), "auth-code")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get user info")
	})
}

// TestGoogleAuthStart covers the entry point of the flow: the redirect to
// Google and the CSRF token it must be paired with. The state cookie and the
// state in the URL are the two halves of one control — Google echoes the query
// parameter back, the browser sends the cookie, and the callback only proceeds
// when they match — so a test that checked either half alone would pass while
// the pair was broken.
func TestGoogleAuthStart(t *testing.T) {
	t.Parallel()

	newHandler := func(env string) (*handlers.OAuthHandler, *config.Config) {
		cfg := &config.Config{
			Server: config.ServerConfig{Env: env},
			App:    config.AppConfig{FrontendURL: "http://frontend.test"},
			OAuth: config.OAuthConfig{
				GoogleClientID:    "client-id-from-config",
				GoogleRedirectURL: "http://localhost:8081/v1/oauth/google/callback",
			},
		}
		return handlers.NewOAuthHandler(new(MockAuthService), service.NewOAuthService(cfg), cfg), cfg
	}

	stateCookie := func(t *testing.T, resp *http.Response) *http.Cookie {
		t.Helper()
		for _, ck := range resp.Cookies() {
			if ck.Name == "oauth_state" {
				return ck
			}
		}
		t.Fatal("expected an oauth_state cookie")
		return nil
	}

	t.Run("redirects to Google carrying the configured client and a state", func(t *testing.T) {
		t.Parallel()

		h, cfg := newHandler("test")
		resp := do(t, newApp(http.MethodGet, "/google", h.GoogleAuth), getReq("/google"))
		assertStatus(t, http.StatusSeeOther, resp.StatusCode)

		authURL, err := url.Parse(resp.Header.Get("Location"))
		require.NoError(t, err)
		assert.Equal(t, "accounts.google.com", authURL.Host)
		assert.Equal(t, "code", authURL.Query().Get("response_type"))
		assert.Equal(t, cfg.OAuth.GoogleClientID, authURL.Query().Get("client_id"))
		assert.Equal(t, cfg.OAuth.GoogleRedirectURL, authURL.Query().Get("redirect_uri"))
		assert.Contains(t, authURL.Query().Get("scope"), "userinfo.email")

		ck := stateCookie(t, resp)
		state := authURL.Query().Get("state")
		assert.NotEmpty(t, state, "the state Google echoes back must not be empty")
		assert.Equal(t, state, ck.Value,
			"the redirect must carry the same state the cookie does, or the callback can never match them")
		assert.True(t, ck.HttpOnly, "page scripts must not read the state cookie")
		assert.Equal(t, 300, ck.MaxAge, "the state cookie outlives the flow it guards if it is not short-lived")
	})

	t.Run("the state is different on every flow", func(t *testing.T) {
		t.Parallel()

		h, _ := newHandler("test")
		app := newApp(http.MethodGet, "/google", h.GoogleAuth)

		first := do(t, app, getReq("/google"))
		second := do(t, app, getReq("/google"))

		if stateCookie(t, first).Value == stateCookie(t, second).Value {
			t.Error("two flows got the same state, so one user's callback can be replayed by another")
		}
	})

	// The state is compared, never parsed, so its format is free — but it leaves
	// in a Set-Cookie value and comes back as a query parameter, and base64
	// padding is an "=" that has to be escaped on the way out and can be lost on
	// the way back. 32 random bytes in unpadded base64url is exactly 43
	// characters; a padded encoding of the same bytes would be 44 and end in "=".
	// Pinning the length and the charset is what keeps a weaker generator from
	// slipping back in unnoticed.
	t.Run("the state is 32 random bytes of unpadded URL-safe base64", func(t *testing.T) {
		t.Parallel()

		h, _ := newHandler("test")
		resp := do(t, newApp(http.MethodGet, "/google", h.GoogleAuth), getReq("/google"))

		state := stateCookie(t, resp).Value
		assert.Len(t, state, 43, "32 random bytes base64url-encode to 43 characters while unpadded")
		assert.NotContains(t, state, "=", "padding in the state is an escape it should not need")
		assert.Regexp(t, `^[A-Za-z0-9_-]+$`, state,
			"the state travels in a cookie and a URL, so every character must be URL-safe")
	})

	// Secure keeps the state cookie off any plain-HTTP leg of the flow, where
	// the same control it protects would otherwise travel in the clear.
	t.Run("the state cookie is Secure in production and not before", func(t *testing.T) {
		t.Parallel()

		h, _ := newHandler("production")
		resp := do(t, newApp(http.MethodGet, "/google", h.GoogleAuth), getReq("/google"))
		assert.True(t, stateCookie(t, resp).Secure, "production must set Secure on the state cookie")

		h, _ = newHandler("development")
		resp = do(t, newApp(http.MethodGet, "/google", h.GoogleAuth), getReq("/google"))
		assert.False(t, stateCookie(t, resp).Secure, "a local HTTP dev flow cannot use a Secure cookie")
	})
}

// TestGoogleCallbackRedirect covers the redirect the browser lands on after
// Google sends the user back to us.
func TestGoogleCallbackRedirect(t *testing.T) {
	t.Parallel()

	newOAuthHandler := func(svc *MockAuthService) *handlers.OAuthHandler {
		cfg := &config.Config{App: config.AppConfig{FrontendURL: "http://frontend.test"}}
		return handlers.NewOAuthHandler(svc, service.NewOAuthService(cfg), cfg)
	}

	// callbackReq builds the request Google would send, carrying the CSRF state
	// cookie the handler set when the flow started.
	callbackReq := func(queryState, cookieState string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "/callback?code=auth-code&state="+queryState, nil)
		req.AddCookie(&http.Cookie{Name: "oauth_state", Value: cookieState})
		return req
	}

	t.Run("success redirects with only a single-use code", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("GoogleOAuthLogin", "auth-code").Return(sampleAuthResp(), nil)
		svc.On("CreateOAuthExchangeCode", mock.Anything, mock.Anything).Return("single-use-code", nil)

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(svc).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "st4te"))

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Location"), "code=single-use-code")
	})

	t.Run("success binds the code to an HttpOnly cookie", func(t *testing.T) {
		t.Parallel()

		var handedToService string
		svc := new(MockAuthService)
		svc.On("GoogleOAuthLogin", "auth-code").Return(sampleAuthResp(), nil)
		svc.On("CreateOAuthExchangeCode", mock.Anything, mock.Anything).
			Run(func(args mock.Arguments) { handedToService = args.String(1) }).
			Return("single-use-code", nil)

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(svc).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "st4te"))

		var binding *http.Cookie
		for _, ck := range resp.Cookies() {
			if ck.Name == "oauth_binding" {
				binding = ck
			}
		}
		require.NotNil(t, binding, "expected an oauth_binding cookie")
		assert.True(t, binding.HttpOnly, "binding must not be readable by page scripts")
		assert.NotEmpty(t, binding.Value)
		assert.Equal(t, handedToService, binding.Value,
			"the cookie must carry the same binding the code was stored against")
	})

	t.Run("success redirect carries no credentials", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("GoogleOAuthLogin", "auth-code").Return(sampleAuthResp(), nil)
		svc.On("CreateOAuthExchangeCode", mock.Anything, mock.Anything).Return("single-use-code", nil)

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(svc).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "st4te"))

		// The whole point of the exchange code: nothing sensitive reaches
		// browser history, Referer headers, or access logs.
		location := resp.Header.Get("Location")
		for _, forbidden := range []string{
			"access_token", "refresh_token", "expires_in",
			"header.payload.sig", "header.refresh.sig",
		} {
			assert.NotContains(t, location, forbidden, "callback URL must not carry %q", forbidden)
		}
	})

	t.Run("mismatched state redirects to the error page", func(t *testing.T) {
		t.Parallel()

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(new(MockAuthService)).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "some-other-state"))

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Location"), "reason=invalid_state")
	})

	t.Run("missing code redirects to the error page", func(t *testing.T) {
		t.Parallel()

		// Google sends the user back with the state intact and no code when the
		// user declines the consent screen. The state check has already passed,
		// so the refusal must land on the error page rather than on a blank
		// callback with an empty code handed to the exchange.
		req := httptest.NewRequest(http.MethodGet, "/callback?state=st4te", nil)
		req.AddCookie(&http.Cookie{Name: "oauth_state", Value: "st4te"})

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(new(MockAuthService)).GoogleCallback)
		resp := do(t, app, req)

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Location"), "reason=no_code")
	})

	t.Run("Google refusing the code redirects to the error page", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("GoogleOAuthLogin", "auth-code").
			Return((*models.AuthResponse)(nil), errors.New("failed to exchange Google code: invalid_grant"))

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(svc).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "st4te"))

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Location"), "reason=oauth_failed")
		svc.AssertNotCalled(t, "CreateOAuthExchangeCode", mock.Anything, mock.Anything)
	})

	t.Run("failure to mint a code redirects to the error page", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("GoogleOAuthLogin", "auth-code").Return(sampleAuthResp(), nil)
		svc.On("CreateOAuthExchangeCode", mock.Anything, mock.Anything).Return("", errors.New("redis unavailable"))

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(svc).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "st4te"))

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Location"), "reason=oauth_failed")
	})
}

// TestGoogleExchange covers trading the callback's single-use code for tokens.
func TestGoogleExchange(t *testing.T) {
	t.Parallel()

	newOAuthHandler := func(svc *MockAuthService) *handlers.OAuthHandler {
		cfg := &config.Config{App: config.AppConfig{FrontendURL: "http://frontend.test"}}
		return handlers.NewOAuthHandler(svc, service.NewOAuthService(cfg), cfg)
	}

	// exchangeReq builds the POST the frontend makes, carrying the binding
	// cookie the callback set. Pass an empty binding to omit the cookie.
	exchangeReq := func(body, binding string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/exchange", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if binding != "" {
			req.AddCookie(&http.Cookie{Name: "oauth_binding", Value: binding})
		}
		return req
	}

	t.Run("valid code plus matching binding returns tokens", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("ExchangeOAuthCode", "single-use-code", "binding-value").Return(sampleAuthResp(), nil)

		app := newApp(http.MethodPost, "/exchange", newOAuthHandler(svc).GoogleExchange)
		resp := do(t, app, exchangeReq(`{"code":"single-use-code"}`, "binding-value"))

		assertStatus(t, http.StatusOK, resp.StatusCode)

		var body map[string]any
		readBody(t, resp, &body)
		assert.Equal(t, "header.payload.sig", body["access_token"])
		assert.Equal(t, "header.refresh.sig", body["refresh_token"])
	})

	t.Run("binding cookie is cleared once spent", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("ExchangeOAuthCode", "single-use-code", "binding-value").Return(sampleAuthResp(), nil)

		app := newApp(http.MethodPost, "/exchange", newOAuthHandler(svc).GoogleExchange)
		resp := do(t, app, exchangeReq(`{"code":"single-use-code"}`, "binding-value"))

		for _, ck := range resp.Cookies() {
			if ck.Name == "oauth_binding" {
				assert.Negative(t, ck.MaxAge, "spent binding cookie must be expired")
				return
			}
		}
		t.Error("expected the binding cookie to be cleared")
	})

	t.Run("missing binding cookie is forwarded as empty, not skipped", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		// The service enforces the binding; the handler must not bypass the
		// check when the cookie is absent.
		svc.On("ExchangeOAuthCode", "single-use-code", "").
			Return(nil, errors.New("oauth exchange code was not issued to this browser"))

		app := newApp(http.MethodPost, "/exchange", newOAuthHandler(svc).GoogleExchange)
		resp := do(t, app, exchangeReq(`{"code":"single-use-code"}`, ""))

		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)
		svc.AssertExpectations(t)
	})

	t.Run("spent or unknown code is rejected", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("ExchangeOAuthCode", "spent", "binding-value").
			Return(nil, errors.New("invalid or expired oauth exchange code"))

		app := newApp(http.MethodPost, "/exchange", newOAuthHandler(svc).GoogleExchange)
		resp := do(t, app, exchangeReq(`{"code":"spent"}`, "binding-value"))

		assertStatus(t, http.StatusUnauthorized, resp.StatusCode)

		var body map[string]string
		readBody(t, resp, &body)
		assert.Equal(t, "invalid_code", body["error"])
	})

	t.Run("empty code is rejected without touching the store", func(t *testing.T) {
		t.Parallel()

		app := newApp(http.MethodPost, "/exchange", newOAuthHandler(new(MockAuthService)).GoogleExchange)
		resp := do(t, app, exchangeReq(`{"code":""}`, "binding-value"))

		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})

	t.Run("malformed body is rejected", func(t *testing.T) {
		t.Parallel()

		app := newApp(http.MethodPost, "/exchange", newOAuthHandler(new(MockAuthService)).GoogleExchange)
		resp := do(t, app, exchangeReq(`{"code":`, "binding-value"))

		assertStatus(t, http.StatusBadRequest, resp.StatusCode)
	})
}
