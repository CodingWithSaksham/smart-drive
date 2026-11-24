package integration_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/redis/go-redis/v9"
)

// cacheKeyPrefix mirrors handlers.userCachePrefix, which is unexported: it is the
// key the handler writes when a session starts and must delete when it ends.
const cacheKeyPrefix = "user_profile:"

// primeProfileCache reads /me with the session's access token, which caches the
// profile, and returns the key it was cached under.
func primeProfileCache(t *testing.T, env *testEnv, auth models.AuthResponse) string {
	t.Helper()

	mustBe(t, http.StatusOK, get(t, env, "/v1/me", auth.AccessToken).StatusCode)

	key := cacheKeyPrefix + auth.User.ID.String()
	if err := env.redis.Get(context.Background(), key).Err(); err != nil {
		t.Fatalf("/me should have cached %s: %v", key, err)
	}
	return key
}

// TestLogoutEvictsTheCachedProfile is the end-to-end half of the logout-eviction
// fix. The handler's unit test proves it deletes the key it is handed; this one
// proves it is handed the right one, which only a real refresh token through a
// real AuthService can show — /logout is not behind RequireAuth, so the identity
// has to come out of the stored row rather than out of Locals.
func TestLogoutEvictsTheCachedProfile(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	auth := signIn(t, env, "logout-cache@example.com")

	// /me primes the cache, so the entry exists before the logout and a
	// passing assertion below cannot be an accident of an empty Redis.
	key := primeProfileCache(t, env, auth)

	resp := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": auth.RefreshToken,
	})
	mustBe(t, http.StatusOK, resp.StatusCode)

	if err := env.redis.Get(ctx, key).Err(); !errors.Is(err, redis.Nil) {
		t.Fatalf("cached profile %s survived logout (Get err = %v)", key, err)
	}
}

// TestLogoutEvictsTheCachedProfileForATokenTheValidatorRefuses is the half the
// first version of the fix missed. A refresh token this service will not parse —
// here an expired one, which is what a validator tightening or a wrapped clock
// produces — is still revoked, and the revoke still has to drop the profile the
// session cached. Those are exactly the sessions that were being left behind: a
// logout that answered 200 while the stale profile stayed readable for the rest
// of its TTL.
//
// The assertion is on the cache and not on the 200 on purpose: the 200 is the
// bug, not the fix, and it is what the old implementation returned.
func TestLogoutEvictsTheCachedProfileForATokenTheValidatorRefuses(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	auth := signIn(t, env, "logout-refused@example.com")

	key := primeProfileCache(t, env, auth)

	// Well-formed, signed by the fixture key, and already expired. Its row is
	// what /logout revokes and what names the user; the token text itself is
	// refused by the validator.
	expired := mintRefreshToken(t, auth.User, -time.Minute)
	seedToken(t, env, expired, auth.User.ID)

	// The service under test refuses this token, which is the premise of the
	// test: if a later change made it validate, this would be a second copy of
	// the test above.
	if _, err := env.authSvc.RefreshToken(ctx, expired); err == nil {
		t.Fatal("the service accepted the expired token, so nothing here is being exercised")
	}

	resp := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": expired,
	})
	mustBe(t, http.StatusOK, resp.StatusCode)

	if err := env.redis.Get(ctx, key).Err(); !errors.Is(err, redis.Nil) {
		t.Fatalf("cached profile %s survived a logout with a token the validator refuses (Get err = %v)", key, err)
	}
}
