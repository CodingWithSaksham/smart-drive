package integration_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
)

// testBinding stands in for the value the browser would present in the
// HttpOnly oauth_binding cookie.
const testBinding = "test-binding-value"

// exchangeTokens builds a recognisable token pair to round-trip through the store.
func exchangeTokens() *models.AuthResponse {
	return &models.AuthResponse{
		AccessToken:  "access.sentinel.token",
		RefreshToken: "refresh.sentinel.token",
		TokenType:    "Bearer",
		ExpiresIn:    900,
	}
}

// TestOAuthExchangeCode exercises the Redis-backed store directly, against real
// Redis. The handler tests mock the service interface, so without this the
// single-use and binding guarantees — the whole security property of the
// exchange code — would be untested.
func TestOAuthExchangeCode(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	t.Run("round-trips the tokens under a short TTL", func(t *testing.T) {
		want := exchangeTokens()

		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, want, testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}
		if code == "" {
			t.Fatal("expected a non-empty code")
		}

		ttl := env.redis.TTL(ctx, "oauth_code:"+code).Val()
		if ttl <= 0 || ttl > 60*time.Second {
			t.Fatalf("expected a TTL within (0, 60s], got %v", ttl)
		}

		got, err := env.authSvc.ExchangeOAuthCode(ctx, code, testBinding)
		if err != nil {
			t.Fatalf("ExchangeOAuthCode: %v", err)
		}
		if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken {
			t.Fatalf("tokens did not round-trip: got %+v want %+v", got, want)
		}
	})

	t.Run("the stored payload never contains the binding in the clear", func(t *testing.T) {
		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, exchangeTokens(), testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}

		raw, err := env.redis.Get(ctx, "oauth_code:"+code).Bytes()
		if err != nil {
			t.Fatalf("get payload: %v", err)
		}
		if strings.Contains(string(raw), testBinding) {
			t.Fatalf("binding must be stored hashed, got %s", raw)
		}
	})

	t.Run("a code can only be spent once", func(t *testing.T) {
		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, exchangeTokens(), testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}

		if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, testBinding); err != nil {
			t.Fatalf("first exchange should succeed: %v", err)
		}
		if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, testBinding); err == nil {
			t.Fatal("second exchange of the same code must fail")
		}
	})

	t.Run("a replay storm still yields exactly one winner", func(t *testing.T) {
		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, exchangeTokens(), testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}

		const attempts = 8
		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			succeeded int
		)
		for range attempts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, testBinding); err == nil {
					mu.Lock()
					succeeded++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()

		if succeeded != 1 {
			t.Fatalf("exactly one racer may spend the code, got %d", succeeded)
		}
	})

	t.Run("a wrong binding is rejected and burns the code", func(t *testing.T) {
		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, exchangeTokens(), testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}

		if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, "not-the-binding"); err == nil {
			t.Fatal("expected a mismatched binding to be rejected")
		}

		// Consumption happens before the binding check, so an attacker holding
		// only a leaked code cannot retry their way in.
		if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, testBinding); err == nil {
			t.Fatal("a failed binding check must still consume the code")
		}
	})

	t.Run("a missing binding is rejected", func(t *testing.T) {
		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, exchangeTokens(), testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}

		if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, ""); err == nil {
			t.Fatal("expected an empty binding to be rejected")
		}
	})

	t.Run("unknown code is rejected", func(t *testing.T) {
		if _, err := env.authSvc.ExchangeOAuthCode(ctx, "never-issued", testBinding); err == nil {
			t.Fatal("expected an error for an unknown code")
		}
	})

	t.Run("empty code is rejected", func(t *testing.T) {
		if _, err := env.authSvc.ExchangeOAuthCode(ctx, "", testBinding); err == nil {
			t.Fatal("expected an error for an empty code")
		}
	})

	t.Run("an expired code is rejected", func(t *testing.T) {
		code, err := env.authSvc.CreateOAuthExchangeCode(ctx, exchangeTokens(), testBinding)
		if err != nil {
			t.Fatalf("CreateOAuthExchangeCode: %v", err)
		}

		// Stand in for the TTL elapsing rather than sleeping 60s.
		if err := env.redis.Del(ctx, "oauth_code:"+code).Err(); err != nil {
			t.Fatalf("del: %v", err)
		}

		if _, err := env.authSvc.ExchangeOAuthCode(ctx, code, testBinding); err == nil {
			t.Fatal("expected an error once the code is gone")
		}
	})
}
