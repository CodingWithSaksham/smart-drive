package unit_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// TestAccessTokenCarriesTheRole holds the writer side of the RBAC contract: the
// role is written from the account row, only the two documented values ever
// leave the generator, and a refresh token carries no role at all — a claim
// nobody reads is a claim that will one day be read by mistake.
func TestAccessTokenCarriesTheRole(t *testing.T) {
	t.Parallel()

	jwtService := setupJWTService(t)

	for _, tc := range []struct {
		name string
		row  string
		want string
	}{
		{"a row holding user", models.RoleUser, models.RoleUser},
		{"a row holding admin", models.RoleAdmin, models.RoleAdmin},
		{
			// A User that was never loaded back from the database holds the Go
			// zero value, because it is the column's default the database
			// applied. The generator writes an ordinary user for it rather than
			// leaving the claim out.
			name: "a user whose role was never set in memory",
			row:  "",
			want: models.RoleUser,
		},
		{
			// Fail closed: anything that is not exactly "admin" is emitted as an
			// ordinary user, so no verifier has to decide what an unrecognized
			// value means.
			name: "a row holding a value that is not exactly admin",
			row:  "Admin",
			want: models.RoleUser,
		},
		{"a row holding a role that does not exist", "superuser", models.RoleUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			user := &models.User{
				ID:            uuid.New(),
				Email:         "role@example.com",
				EmailVerified: true,
				Role:          tc.row,
			}

			accessToken, err := jwtService.GenerateAccessToken(user)
			if err != nil {
				t.Fatalf("GenerateAccessToken() error = %v", err)
			}
			if got := decodeToken(t, accessToken).claimValue(t, "role"); got != tc.want {
				t.Errorf("access token role = %q, want %q", got, tc.want)
			}

			refreshToken, err := jwtService.GenerateRefreshToken(user)
			if err != nil {
				t.Fatalf("GenerateRefreshToken() error = %v", err)
			}
			if got, ok := decodeToken(t, refreshToken)["role"]; ok {
				t.Errorf("the refresh token carries role = %v, want the claim absent", got)
			}
		})
	}
}

// TestValidatorDoesNotRequireTheRole pins the property every refresh token
// depends on: the shared validator must not require a role, because a refresh
// token has none and would be refused if it did. The last row also keeps an
// unfamiliar value from being treated as a validation failure here — the rule
// that anything but exactly "admin" is an ordinary user belongs to the verifier
// reading the claim, not to the parser.
func TestValidatorDoesNotRequireTheRole(t *testing.T) {
	t.Parallel()

	jwtService := setupJWTService(t)
	fixture := fixtureKey(t)
	user := &models.User{
		ID:            uuid.New(),
		Email:         "role@example.com",
		EmailVerified: true,
		Role:          models.RoleUser,
	}

	wellFormed := func() jwt.MapClaims {
		now := time.Now()
		return jwt.MapClaims{
			"sub":     user.ID.String(),
			"user_id": user.ID.String(),
			"iss":     testIssuer,
			"aud":     testAudience,
			"iat":     now.Unix(),
			"exp":     now.Add(time.Hour).Unix(),
		}
	}
	carrying := func(role string) func() (string, error) {
		return func() (string, error) {
			claims := wellFormed()
			claims["role"] = role
			return sign(jwt.SigningMethodRS256, fixture, claims)
		}
	}

	for _, tc := range []struct {
		name     string
		build    func() (string, error)
		wantRole string
	}{
		{
			// The real thing, not a hand-built one: a refresh token has no role
			// claim, and it has to validate.
			name:  "a refresh token, which carries no role claim",
			build: func() (string, error) { return jwtService.GenerateRefreshToken(user) },
		},
		{"a token carrying role user", carrying(models.RoleUser), models.RoleUser},
		{"a token carrying role admin", carrying(models.RoleAdmin), models.RoleAdmin},
		{"a token carrying a role this service never writes", carrying("superuser"), "superuser"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tokenString, err := tc.build()
			if err != nil {
				t.Fatalf("build token: %v", err)
			}

			claims, err := jwtService.ValidateToken(tokenString)
			if err != nil {
				t.Fatalf("ValidateToken() error = %v, want the validator to accept a token whatever its role claim", err)
			}
			if claims.Role != tc.wantRole {
				t.Errorf("ValidateToken() Role = %q, want %q", claims.Role, tc.wantRole)
			}
		})
	}
}

// TestHandEditedRoleClaimFailsSignature is the escalation attempt the token
// itself is supposed to refuse: the claim lives inside the signed payload, so
// editing it in place — the one way a client could try to promote itself —
// invalidates the signature. The first assertion is the control: the same token,
// unedited, is accepted.
func TestHandEditedRoleClaimFailsSignature(t *testing.T) {
	t.Parallel()

	jwtService := setupJWTService(t)
	user := &models.User{
		ID:            uuid.New(),
		Email:         "role@example.com",
		EmailVerified: true,
		Role:          models.RoleUser,
	}

	tokenString, err := jwtService.GenerateAccessToken(user)
	if err != nil {
		t.Fatalf("GenerateAccessToken() error = %v", err)
	}
	if _, err := jwtService.ValidateToken(tokenString); err != nil {
		t.Fatalf("control: the unedited token was refused: %v", err)
	}

	edited := rewriteClaim(t, tokenString, "role", models.RoleAdmin)
	if edited == tokenString {
		t.Fatal("rewriting the claim returned the same token — this test proves nothing")
	}
	if got := decodeToken(t, edited).claimValue(t, "role"); got != models.RoleAdmin {
		t.Fatalf("the rewritten token carries role = %q, want %q", got, models.RoleAdmin)
	}

	_, err = jwtService.ValidateToken(edited)
	if err == nil {
		t.Fatal("ValidateToken() accepted a token whose role claim was edited in place")
	}
	if !strings.Contains(err.Error(), "signature") {
		t.Errorf("ValidateToken() error = %v, want a signature failure", err)
	}
}

// TestRegisterBodyCannotGrantARole is the registration escalation attempt, at
// the boundary every request crosses first. It asserts absence rather than a
// rejection: the body is decoded into a struct with no role field, so the extra
// fields are dropped before any code sees them, and the call the service
// receives carries the email and the password and nothing else. What the
// service then stores is asserted against the database in the integration half
// of this pair.
func TestRegisterBodyCannotGrantARole(t *testing.T) {
	t.Parallel()

	// Exact arguments, not mock.Anything: a role that reached the service would
	// arrive as an unexpected call and fail here.
	svc := new(MockAuthService)
	svc.Test(t)
	svc.On("Register", "escalate@example.com", "pass1234").Return(nil).Once()

	h := handlers.NewAuthHandler(svc, noopCache(t), 15*time.Minute)
	app := newApp(http.MethodPost, "/register", h.Register)

	resp := do(t, app, postJSON(t, "/register", map[string]any{
		"email":    "escalate@example.com",
		"password": "pass1234",
		"role":     models.RoleAdmin,
		"admin":    true,
		"is_admin": true,
	}))
	assertStatus(t, http.StatusOK, resp.StatusCode)

	svc.AssertExpectations(t)
}

// rewriteClaim re-signs nothing: it decodes the payload of a token, replaces one
// claim and puts the token back together with its original signature, which is
// exactly what a client holding a token can do. Only the payload is base64url,
// so the edit is invisible to anyone who does not verify the signature.
func rewriteClaim(t *testing.T, tokenString, claim string, value any) string {
	t.Helper()

	parts := strings.Split(tokenString, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts, want 3", len(parts))
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	claims[claim] = value
	edited, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}

	return parts[0] + "." + base64.RawURLEncoding.EncodeToString(edited) + "." + parts[2]
}
