package unit_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/stretchr/testify/assert"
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

	t.Run("success redirects with a decimal expires_in", func(t *testing.T) {
		t.Parallel()

		svc := new(MockAuthService)
		svc.On("GoogleOAuthLogin", "auth-code").Return(sampleAuthResp(), nil)

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(svc).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "st4te"))

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)

		location := resp.Header.Get("Location")
		// sampleAuthResp sets ExpiresIn to 900. Regression guard: this was
		// previously rendered with string(rune(900)), one garbage codepoint.
		assert.Contains(t, location, "expires_in=900", "redirect must carry a decimal expires_in")
		assert.Contains(t, location, "access_token=header.payload.sig")
	})

	t.Run("mismatched state redirects to the error page", func(t *testing.T) {
		t.Parallel()

		app := newApp(http.MethodGet, "/callback", newOAuthHandler(new(MockAuthService)).GoogleCallback)
		resp := do(t, app, callbackReq("st4te", "some-other-state"))

		assertStatus(t, http.StatusSeeOther, resp.StatusCode)
		assert.Contains(t, resp.Header.Get("Location"), "reason=invalid_state")
	})
}
