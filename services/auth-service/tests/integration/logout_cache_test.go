package integration_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/redis/go-redis/v9"
)

// cacheKeyPrefix mirrors handlers.userCachePrefix, which is unexported: it is the
// key the handler writes when a session starts and must delete when it ends.
const cacheKeyPrefix = "user_profile:"

// TestLogoutEvictsTheCachedProfile is the end-to-end half of the logout-eviction
// fix. The handler's unit test proves it deletes the key it is handed; this one
// proves it is handed the right one, which only a real refresh token through a
// real AuthService can show — /logout is not behind RequireAuth, so the identity
// has to come out of the token rather than out of Locals.
func TestLogoutEvictsTheCachedProfile(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	auth := registerAndVerify(t, env, "logout-cache@example.com", "securepass1")

	// /verify-otp primes the cache, so the entry exists before the logout and a
	// passing assertion below cannot be an accident of an empty Redis.
	key := cacheKeyPrefix + auth.User.ID.String()
	if err := env.redis.Get(ctx, key).Err(); err != nil {
		t.Fatalf("verify-otp should have primed %s: %v", key, err)
	}

	resp := post(t, env, "/v1/logout", map[string]string{
		"refresh_token": auth.RefreshToken,
	})
	mustBe(t, http.StatusOK, resp.StatusCode)

	if err := env.redis.Get(ctx, key).Err(); !errors.Is(err, redis.Nil) {
		t.Fatalf("cached profile %s survived logout (Get err = %v)", key, err)
	}
}
