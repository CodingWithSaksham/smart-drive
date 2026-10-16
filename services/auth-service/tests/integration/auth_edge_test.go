package integration_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"
	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// doWithAuthHeader sends a GET carrying whatever Authorization value the case
// needs. The shared get helper can only build a well-formed one, and the
// malformed shapes are the point here.
func doWithAuthHeader(t *testing.T, env *testEnv, path, header string) *http.Response {
	t.Helper()

	if err := clearRateLimits(env.redis); err != nil {
		t.Fatalf("clear rate limits: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, path, nil)
	if header != "" {
		req.Header.Set("Authorization", header)
	}
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: requestTimeout})
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp
}

// TestRequireAuthRejectsMalformedHeaders covers the shapes a client sends that
// are not "Bearer <token>". Every one of them is a 401, so the assertion is the
// message: it distinguishes "you sent nothing we can read" from "the token you
// sent is no good", and a handler that collapsed the two would still pass a
// test that only checked the status.
func TestRequireAuthRejectsMalformedHeaders(t *testing.T) {
	env := newTestEnv(t)
	auth := registerAndVerify(t, env, "malformed-header@example.com", "securepass1")

	for _, tc := range []struct {
		name   string
		header string
	}{
		{"Bearer with no token", "Bearer"},
		{"a scheme this service does not issue", "Basic dXNlcjpwYXNz"},
		{"the right scheme in the wrong case", "bearer " + auth.AccessToken},
		{"a bare token with no scheme", auth.AccessToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := doWithAuthHeader(t, env, "/v1/me", tc.header)
			mustBe(t, http.StatusUnauthorized, resp.StatusCode)

			var body models.ErrorResponse
			decodeJSON(t, resp, &body)
			if body.Message != "Invalid authorization header format" {
				t.Errorf("message = %q, want the format complaint — this header is readable, the token in it is not the problem", body.Message)
			}
		})
	}
}

// TestRequireAuthRejectsATokenForADeletedUser is the other 401 on the same
// route: a token that is perfectly valid and a user who no longer exists. The
// message is asserted because both failures are 401s and only one of them is a
// lie — reporting "invalid token" would send a caller to re-authenticate
// against an account that is gone.
func TestRequireAuthRejectsATokenForADeletedUser(t *testing.T) {
	env := newTestEnv(t)
	auth := registerAndVerify(t, env, "deleted-user@example.com", "securepass1")

	if err := env.db.Exec("DELETE FROM users WHERE id = ?", auth.User.ID).Error; err != nil {
		t.Fatalf("delete user: %v", err)
	}

	resp := doWithAuthHeader(t, env, "/v1/me", "Bearer "+auth.AccessToken)
	mustBe(t, http.StatusUnauthorized, resp.StatusCode)

	var body models.ErrorResponse
	decodeJSON(t, resp, &body)
	if body.Message != "User not found" {
		t.Errorf("message = %q, want the missing account to be named", body.Message)
	}
}

// TestRefreshTokenHonoursTheStoredExpiry covers the expiry the database holds.
// The JWT's own exp is validated on the way in, so a refresh token whose row
// expired while the token itself has not is the case only the stored time can
// catch — and it is the one #63 is about.
func TestRefreshTokenHonoursTheStoredExpiry(t *testing.T) {
	env := newTestEnv(t)
	auth := registerAndVerify(t, env, "stored-expiry@example.com", "securepass1")

	if err := env.db.Model(&models.RefreshToken{}).
		Where("token_hash = ?", utils.HashToken(auth.RefreshToken)).
		Update("expires_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatalf("age the stored row: %v", err)
	}

	resp := post(t, env, "/v1/refresh", map[string]string{"refresh_token": auth.RefreshToken})
	mustBe(t, http.StatusUnauthorized, resp.StatusCode)

	var body models.ErrorResponse
	decodeJSON(t, resp, &body)
	if body.Message != "refresh token expired" {
		t.Errorf("message = %q, want the stored expiry to be the reason", body.Message)
	}
}

// TestRefreshTokenRefusesADeletedAccount: the account a live refresh token names
// is deleted, and the refresh must end rather than mint a fresh pair for a user
// id nothing can look up.
//
// refresh_tokens.user_id carries the foreign key models.RefreshToken declares —
// OnDelete:CASCADE — so the delete takes the token row with it and the refusal
// arrives at the token lookup, one step earlier than the user lookup the service
// would otherwise reach on this path. Both ends refuse a session that cannot be
// continued; what this pins is that the row does not outlive the account and no
// pair is minted around its absence.
func TestRefreshTokenRefusesADeletedAccount(t *testing.T) {
	env := newTestEnv(t)
	auth := registerAndVerify(t, env, "deleted-refresh@example.com", "securepass1")

	if err := env.db.Exec("DELETE FROM users WHERE id = ?", auth.User.ID).Error; err != nil {
		t.Fatalf("delete user: %v", err)
	}

	var rows int64
	if err := env.db.Model(&models.RefreshToken{}).Where("user_id = ?", auth.User.ID).
		Count(&rows).Error; err != nil {
		t.Fatalf("count refresh tokens: %v", err)
	}
	if rows != 0 {
		t.Errorf("refresh token rows for the deleted account = %d, want 0", rows)
	}

	resp := post(t, env, "/v1/refresh", map[string]string{"refresh_token": auth.RefreshToken})
	mustBe(t, http.StatusUnauthorized, resp.StatusCode)

	var body models.ErrorResponse
	decodeJSON(t, resp, &body)
	if body.Message != "refresh token not found" {
		t.Errorf("message = %q, want the refresh refused — the row is gone with the account", body.Message)
	}
}

// TestLoginRefusesAnAccountWithNoPassword stores a user the way the OAuth
// callback does — a provider, an id, and no password hash at all — and logs in
// with a password. The nil hash is the whole case: reading through it would
// panic into the recover middleware and answer 500 for what is an ordinary
// wrong-credentials attempt.
func TestLoginRefusesAnAccountWithNoPassword(t *testing.T) {
	env := newTestEnv(t)

	provider, oauthID := "google", "google-only-"+uuid.NewString()
	user := &models.User{
		ID:            uuid.New(),
		Email:         "oauth-only@example.com",
		EmailVerified: true,
		OAuthProvider: &provider,
		OAuthID:       &oauthID,
		CreatedAt:     time.Now(),
		UpdatedAt:     time.Now(),
	}
	if err := env.db.Create(user).Error; err != nil {
		t.Fatalf("create oauth-only user: %v", err)
	}

	resp := post(t, env, "/v1/login", map[string]string{
		"email": "oauth-only@example.com", "password": "securepass1",
	})
	mustBe(t, http.StatusUnauthorized, resp.StatusCode)

	var body models.ErrorResponse
	decodeJSON(t, resp, &body)
	if body.Message != "Invalid email or password" {
		t.Errorf("message = %q, want the same refusal every bad login gets — not a hint that this account is passwordless", body.Message)
	}

	// The account must still be there: a failed login is not a delete.
	var count int64
	if err := env.db.Model(&models.User{}).Where("id = ?", user.ID).Count(&count).Error; err != nil {
		t.Fatalf("count user: %v", err)
	}
	if count != 1 {
		t.Errorf("user row count = %d, want 1", count)
	}
}

// TestServiceValidationRejectsBeforeTouchingTheStore covers the guards at the
// top of the three entry points the HTTP layer does not check itself. Each one
// is asserted on its message, because the property is not "an error came back"
// but "the input was refused as malformed before any lookup happened" — the
// alternative is a failed query wearing the same status code.
func TestServiceValidationRejectsBeforeTouchingTheStore(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	for _, tc := range []struct {
		name    string
		call    func() error
		wantErr string
	}{
		{
			"Login with an unparseable email",
			func() error { _, err := env.authSvc.Login(ctx, "not-an-email", "securepass1"); return err },
			"invalid email format",
		},
		{
			"Login with a password under the minimum",
			func() error { _, err := env.authSvc.Login(ctx, "valid@example.com", "short"); return err },
			"password must be at least 8 characters",
		},
		{
			"VerifyOTP with an unparseable email",
			func() error { _, err := env.authSvc.VerifyOTP(ctx, "not-an-email", "123456"); return err },
			"invalid email format",
		},
		{
			"VerifyOTP with a code that is not six digits",
			func() error { _, err := env.authSvc.VerifyOTP(ctx, "valid@example.com", "12"); return err },
			"OTP must be 6 digits",
		},
		{
			"ResendOTP with an unparseable email",
			func() error { return env.authSvc.ResendOTP(ctx, "not-an-email") },
			"invalid email format",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.call()
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want it to say %q", err, tc.wantErr)
			}
		})
	}
}

// TestExchangeOAuthCodeRejectsACorruptPayload covers a stored value that is not
// the payload the writer stored — a key written by another version, a partial
// write. The code is consumed either way, so the interesting assertion is the
// second call: a corrupt entry must not leave the code redeemable.
func TestExchangeOAuthCodeRejectsACorruptPayload(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	const code = "corrupt-payload-code"
	if err := env.redis.Set(ctx, "oauth_code:"+code, "not the payload", time.Minute).Err(); err != nil {
		t.Fatalf("seed corrupt payload: %v", err)
	}

	_, err := env.authSvc.ExchangeOAuthCode(ctx, code, "binding")
	if err == nil {
		t.Fatal("ExchangeOAuthCode() accepted a value it could not decode")
	}
	if !strings.Contains(err.Error(), "failed to decode oauth exchange payload") {
		t.Errorf("error = %q, want the decode failure named", err)
	}

	if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, "binding"); err == nil {
		t.Error("the corrupt entry was left redeemable after the failed decode")
	}
}
