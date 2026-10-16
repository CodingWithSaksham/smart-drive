// RBAC escalation tests: every way a client could try to promote itself, run
// against the real database, the real service and the real repository — the
// seeding procedure the ROADMAP documents is what these tests do to their own
// database, so a change to the procedure is a change to a test.
//
// Nothing here goes through an HTTP route. The escalation attempts are about the
// row and the token, and the service layer is where both are decided, so the
// tests call it directly: they do not depend on the route table, and no path
// rename can break them.
//
// No top-level t.Parallel() here, for the reason the rest of this package
// documents: newTestEnv truncates users and refresh_tokens on every call, so a
// reset landing after a peer's first write would delete that peer's rows.
package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/database"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/repository"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
	"gorm.io/gorm"
)

const rbacPassword = "pass1234"

// rbacJWTService is the service the tests use to read the tokens the flows mint:
// the same configured pair newTestEnv wires, over the committed test keypair.
func rbacJWTService(t *testing.T) *service.JWTService {
	t.Helper()

	jwtService, err := service.NewJWTService(&config.Config{
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			AccessTokenExpiry:  15 * time.Minute,
			RefreshTokenExpiry: 7 * 24 * time.Hour,
			Issuer:             "auth-service",
			Audience:           "smartdrive",
		},
	})
	if err != nil {
		t.Fatalf("init JWT service: %v", err)
	}
	return jwtService
}

// rbacVerifiedUser takes an account through the flows that create one —
// registration, then verification, which is also the first token issuance — and
// returns what verification handed back.
func rbacVerifiedUser(t *testing.T, env *testEnv, email string) *models.AuthResponse {
	t.Helper()

	ctx := context.Background()
	if err := env.authSvc.Register(ctx, email, rbacPassword); err != nil {
		t.Fatalf("Register(%s): %v", email, err)
	}
	otp := env.emailer.lastOTPFor(email)
	if otp == "" {
		t.Fatalf("no OTP was captured for %s", email)
	}
	resp, err := env.authSvc.VerifyOTP(ctx, email, otp)
	if err != nil {
		t.Fatalf("VerifyOTP(%s): %v", email, err)
	}
	return resp
}

// rbacStoredRole reads the column straight from the row, which is the thing the
// escalation attempts are asserted against: registration answers 200 whatever
// the body said, so the absence has to be observed where it would have landed.
func rbacStoredRole(t *testing.T, db *gorm.DB, email string) string {
	t.Helper()

	var role string
	if err := db.Raw("SELECT role FROM users WHERE email = ?", email).Scan(&role).Error; err != nil {
		t.Fatalf("read the role of %s: %v", email, err)
	}
	return role
}

// rbacClaim reads one claim from a token without verifying it — the way a
// consumer reads the payload. ok is false when the claim is absent, which is
// what a refresh token's role has to be.
func rbacClaim(t *testing.T, tokenString, name string) (string, bool) {
	t.Helper()

	token, _, err := jwt.NewParser().ParseUnverified(tokenString, jwt.MapClaims{})
	if err != nil {
		t.Fatalf("ParseUnverified() error = %v", err)
	}
	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatalf("claims = %T, want jwt.MapClaims", token.Claims)
	}
	value, ok := claims[name]
	if !ok {
		return "", false
	}
	s, ok := value.(string)
	if !ok {
		t.Fatalf("%s = %v (%T), want a string", name, value, value)
	}
	return s, true
}

// rbacAccessTokenRole is the claim read the way the ROADMAP tells every verifier
// to read it: anything that is not exactly "admin" is an ordinary user.
func rbacAccessTokenRole(t *testing.T, tokenString string) string {
	t.Helper()

	if role, _ := rbacClaim(t, tokenString, "role"); role == models.RoleAdmin {
		return models.RoleAdmin
	}
	return models.RoleUser
}

// withLegacyUsersTable rebuilds users without the role column — the table as it
// stood before the column existed — puts one row in it, and runs the service's
// own migration over it: NewPostgresDB, whose AutoMigrate call is the schema
// history. The table is put back the way the migration leaves it on cleanup.
func withLegacyUsersTable(t *testing.T, env *testEnv, email string) {
	t.Helper()

	// The table as the model produced it before this change: everything but role.
	if err := env.db.Exec("DROP TABLE users CASCADE").Error; err != nil {
		t.Fatalf("drop the migrated users table: %v", err)
	}
	err := env.db.Exec(`
		CREATE TABLE users (
			id uuid PRIMARY KEY,
			email text NOT NULL,
			password_hash text,
			email_verified boolean DEFAULT false,
			oauth_provider varchar(50),
			oauth_id varchar(255),
			created_at timestamptz,
			updated_at timestamptz
		)`).Error
	if err != nil {
		t.Fatalf("create the pre-role users table: %v", err)
	}
	if err := env.db.Exec("CREATE UNIQUE INDEX idx_users_email ON users(email)").Error; err != nil {
		t.Fatalf("index the pre-role users table: %v", err)
	}
	passwordHash := "not-a-real-hash"
	if err := env.db.Exec(
		"INSERT INTO users (id, email, password_hash, email_verified, created_at, updated_at) VALUES (?, ?, ?, ?, now(), now())",
		uuid.New(), email, passwordHash, false,
	).Error; err != nil {
		t.Fatalf("insert the pre-role row: %v", err)
	}

	t.Cleanup(func() {
		if err := env.db.Exec("DROP TABLE users CASCADE").Error; err != nil {
			t.Errorf("drop the legacy users table: %v", err)
			return
		}
		rbacMigrate(t)
	})

	rbacMigrate(t)

	var columns int64
	if err := env.db.Raw(
		"SELECT count(*) FROM information_schema.columns WHERE table_name = 'users' AND column_name = 'role'",
	).Scan(&columns).Error; err != nil {
		t.Fatalf("look for the role column: %v", err)
	}
	if columns == 0 {
		t.Fatal("AutoMigrate did not add the role column to the existing users table")
	}
}

// rbacMigrate runs the service's own migration over this test's database and
// closes the pool it opened. The call is for AutoMigrate's effect — the handle
// is discarded — so the pool goes with it rather than staying open for the rest
// of the run.
func rbacMigrate(t *testing.T) {
	t.Helper()

	db, err := database.NewPostgresDB(rbacDatabaseURL(t))
	if err != nil {
		t.Fatalf("AutoMigrate: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("underlying pool: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close the migration pool: %v", err)
	}
}

func rbacDatabaseURL(t *testing.T) string {
	t.Helper()

	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Fatal("DATABASE_URL is not set — run via the auth-test compose service")
	}
	return url
}

// rbacCheckConstraintName returns the name of the CHECK constraint on users,
// failing when the table has none. The name is read from the catalogue rather
// than hard-coded, so the assertion that follows proves that *this* constraint
// is what refused the write.
func rbacCheckConstraintName(t *testing.T, db *gorm.DB) string {
	t.Helper()

	var name string
	if err := db.Raw(
		"SELECT conname FROM pg_constraint WHERE conrelid = 'users'::regclass AND contype = 'c' LIMIT 1",
	).Scan(&name).Error; err != nil {
		t.Fatalf("read the check constraints on users: %v", err)
	}
	if name == "" {
		t.Fatal("users has no CHECK constraint — nothing enforces the fail-closed role policy")
	}
	return name
}

// TestRBACExistingRowMigratesToUser: the rows already in the table when the
// column arrives read user without a backfill statement. Asserted by migrating a
// real pre-role table that already holds a row, not by assuming the default
// reaches it.
func TestRBACExistingRowMigratesToUser(t *testing.T) {
	env := newTestEnv(t)
	const email = "pre-role@example.com"

	withLegacyUsersTable(t, env, email)

	if got := rbacStoredRole(t, env.db, email); got != models.RoleUser {
		t.Errorf("the row that predates the column reads %q, want %q", got, models.RoleUser)
	}
}

// TestRBACCheckConstraintConstrainsAMigratedTable: the same migration, asserted
// for the constraint instead of the default. A fresh table gets its CHECK inline
// in CREATE TABLE, an existing one gets it added afterwards, and it is the
// existing one every deployed database is.
func TestRBACCheckConstraintConstrainsAMigratedTable(t *testing.T) {
	env := newTestEnv(t)
	const email = "pre-role@example.com"

	withLegacyUsersTable(t, env, email)
	constraint := rbacCheckConstraintName(t, env.db)

	// The typo the documented seeding step cannot otherwise distinguish from a
	// promotion: it would report UPDATE 1 and quietly leave a plain user.
	err := env.db.Exec("UPDATE users SET role = ? WHERE email = ?", "Admin", email).Error
	if err == nil {
		t.Fatal("the database accepted 'Admin' — the fail-closed policy is not enforced")
	}
	if !strings.Contains(err.Error(), constraint) {
		t.Errorf("UPDATE error = %v, want it to name the %s constraint", err, constraint)
	}

	// The control: the value the column is for is accepted, so the refusal above
	// is the constraint rejecting one value and not the column rejecting writes.
	result := env.db.Exec("UPDATE users SET role = ? WHERE email = ?", models.RoleAdmin, email)
	if result.Error != nil {
		t.Fatalf("the database refused 'admin': %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Errorf("UPDATE admin affected %d rows, want 1", result.RowsAffected)
	}
}

// TestRBACCheckConstraintRejectsValuesOutsideTheTwoRoles holds the two roles to
// the column itself, on the schema AutoMigrate builds from nothing, so a value
// nobody may hold cannot arrive through an operator statement, a future endpoint
// or a hand-edited database.
func TestRBACCheckConstraintRejectsValuesOutsideTheTwoRoles(t *testing.T) {
	env := newTestEnv(t)
	const email = "constrained@example.com"

	user := &models.User{ID: uuid.New(), Email: email, EmailVerified: true, CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := env.db.Create(user).Error; err != nil {
		t.Fatalf("create a user: %v", err)
	}
	if got := rbacStoredRole(t, env.db, email); got != models.RoleUser {
		t.Errorf("a newly created account reads %q, want %q", got, models.RoleUser)
	}

	constraint := rbacCheckConstraintName(t, env.db)

	for _, bad := range []string{"Admin", "ADMIN", "administrator", "superuser", ""} {
		t.Run(fmt.Sprintf("role %q", bad), func(t *testing.T) {
			err := env.db.Exec("UPDATE users SET role = ? WHERE email = ?", bad, email).Error
			if err == nil {
				t.Fatalf("the database accepted role = %q", bad)
			}
			if !strings.Contains(err.Error(), constraint) {
				t.Errorf("UPDATE error = %v, want it to name the %s constraint", err, constraint)
			}
		})
	}

	// The control: a write of a documented value still lands, so the refusals
	// above are the constraint and not a table nobody can write to.
	result := env.db.Exec("UPDATE users SET role = ? WHERE email = ?", models.RoleAdmin, email)
	if result.Error != nil {
		t.Fatalf("the database refused 'admin': %v", result.Error)
	}
	if got := rbacStoredRole(t, env.db, email); got != models.RoleAdmin {
		t.Errorf("after the promotion the row reads %q, want %q", got, models.RoleAdmin)
	}
}

// TestRBACRegistrationBodyCannotSetARole: the registration body is the first way
// in. There is no rejection to observe — the body is decoded into a struct with
// no role field, so the extra fields are dropped before any code sees them, and
// the assertion belongs on the row that gets written.
func TestRBACRegistrationBodyCannotSetARole(t *testing.T) {
	env := newTestEnv(t)
	const email = "register-escalation@example.com"

	body := `{"email":"` + email + `","password":"` + rbacPassword + `","role":"admin","admin":true,"is_admin":true}`

	// Exactly what the handler does with the request body.
	var req models.RegisterRequest
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatalf("decode the registration body: %v", err)
	}

	ctx := context.Background()
	if err := env.authSvc.Register(ctx, req.Email, req.Password); err != nil {
		t.Fatalf("Register: %v", err)
	}

	if got := rbacStoredRole(t, env.db, email); got != models.RoleUser {
		t.Errorf("an account registered by a body carrying role=admin reads %q, want %q", got, models.RoleUser)
	}
}

// TestRBACOAuthLoginCannotSetARole: the provider's profile is the second way in.
// The stub answers with a profile that tries to promote itself; the account it
// creates, and the token minted from it, are ordinary. Until the fix in
// oauth_lookup_test.go this test could not run at all: GoogleOAuthLogin never
// reached the construction it asserts on, because its first call, FindByOAuth,
// queried columns the schema does not have.
func TestRBACOAuthLoginCannotSetARole(t *testing.T) {
	env := newTestEnv(t)
	const email = "oauth-escalation@example.com"

	jwtService := rbacJWTService(t)
	authSvc := service.NewAuthService(
		repository.NewUserRepository(env.db),
		repository.NewTokenRepository(env.db),
		jwtService,
		env.emailer,
		rbacStubGoogle(t),
		env.redis,
	)

	resp, err := authSvc.GoogleOAuthLogin(context.Background(), "stub-code")
	if err != nil {
		t.Fatalf("GoogleOAuthLogin: %v", err)
	}

	if got := rbacStoredRole(t, env.db, email); got != models.RoleUser {
		t.Errorf("an account created through OAuth reads %q, want %q", got, models.RoleUser)
	}
	if got := rbacAccessTokenRole(t, resp.AccessToken); got != models.RoleUser {
		t.Errorf("the token minted for a new OAuth account carries role %q, want %q", got, models.RoleUser)
	}
}

// TestRBACRefreshedTokenTakesTheRoleFromTheRow: the refresh flow is the third
// way in. It cannot add a role to a token that has none, and the access token it
// mints takes its role from the row at that moment — up after a promotion, back
// down after a demotion — never from the token that was presented.
func TestRBACRefreshedTokenTakesTheRoleFromTheRow(t *testing.T) {
	env := newTestEnv(t)
	const email = "refresh-escalation@example.com"

	ctx := context.Background()
	first := rbacVerifiedUser(t, env, email)

	if _, ok := rbacClaim(t, first.RefreshToken, "role"); ok {
		t.Fatal("the refresh token issued at verification carries a role claim")
	}

	if err := env.db.Exec("UPDATE users SET role = ? WHERE email = ?", models.RoleAdmin, email).Error; err != nil {
		t.Fatalf("promote the account: %v", err)
	}

	refreshed, err := env.authSvc.RefreshToken(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("RefreshToken: %v", err)
	}
	if _, ok := rbacClaim(t, refreshed.RefreshToken, "role"); ok {
		t.Error("a refresh minted a refresh token carrying a role claim")
	}
	if got := rbacAccessTokenRole(t, refreshed.AccessToken); got != models.RoleAdmin {
		t.Errorf("after a promotion the refreshed access token carries role %q, want %q", got, models.RoleAdmin)
	}

	if err := env.db.Exec("UPDATE users SET role = ? WHERE email = ?", models.RoleUser, email).Error; err != nil {
		t.Fatalf("demote the account: %v", err)
	}

	demoted, err := env.authSvc.RefreshToken(ctx, refreshed.RefreshToken)
	if err != nil {
		t.Fatalf("RefreshToken after the demotion: %v", err)
	}
	if got := rbacAccessTokenRole(t, demoted.AccessToken); got != models.RoleUser {
		t.Errorf("after a demotion the refreshed access token carries role %q, want %q", got, models.RoleUser)
	}
}

// TestRBACSeededAdministratorGetsAnAdminToken runs the ROADMAP's seeding step —
// the UPDATE, executed against this test's own database, with the row count it
// says to confirm — and then the sign-in that makes the role visible in a token.
func TestRBACSeededAdministratorGetsAnAdminToken(t *testing.T) {
	env := newTestEnv(t)
	const email = "seeded-admin@example.com"

	ctx := context.Background()
	rbacVerifiedUser(t, env, email)

	result := env.db.Exec("UPDATE users SET role = 'admin' WHERE email = ?", email)
	if result.Error != nil {
		t.Fatalf("the seeding statement: %v", result.Error)
	}
	if result.RowsAffected != 1 {
		t.Fatalf("the seeding statement moved %d rows, want 1 — no account matches that email", result.RowsAffected)
	}
	if got := rbacStoredRole(t, env.db, email); got != models.RoleAdmin {
		t.Fatalf("after seeding the row reads %q, want %q", got, models.RoleAdmin)
	}

	resp, err := env.authSvc.Login(ctx, email, rbacPassword)
	if err != nil {
		t.Fatalf("Login: %v", err)
	}

	if role, ok := rbacClaim(t, resp.AccessToken, "role"); !ok || role != models.RoleAdmin {
		t.Errorf("the access token of a seeded administrator carries role = %q (present %v), want %q", role, ok, models.RoleAdmin)
	}
	// The role is a field of the account, so it travels in the user object the
	// response already carries: a client can render it without reading a token.
	if resp.User.Role != models.RoleAdmin {
		t.Errorf("the user object in the response carries role = %q, want %q", resp.User.Role, models.RoleAdmin)
	}
	if _, ok := rbacClaim(t, resp.RefreshToken, "role"); ok {
		t.Error("the refresh token issued to a seeded administrator carries a role claim")
	}
}

// rbacStubGoogle stands in for the two endpoints GoogleOAuthLogin talks to and
// answers the userinfo call with a profile that tries to promote itself. The
// profile is what a client would reach for if it could: the provider's document
// is under the attacker's control in the sense that its fields are unknown to
// this service, and none of them is a role.
func rbacStubGoogle(t *testing.T) *service.OAuthService {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"stub-token","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("/userinfo/v2/me", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "google-rbac-1",
			"email": "oauth-escalation@example.com",
			"verified_email": true,
			"name": "Ada L",
			"picture": "http://img/p.png",
			"role": "admin",
			"admin": true,
			"is_admin": true
		}`))
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	return service.NewOAuthService(&config.Config{}, service.WithGoogleOAuth(&oauth2.Config{
		ClientID:     "stub-client",
		ClientSecret: "stub-secret",
		RedirectURL:  "http://localhost/callback",
		Endpoint: oauth2.Endpoint{
			TokenURL:  server.URL + "/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
	}, server.URL))
}
