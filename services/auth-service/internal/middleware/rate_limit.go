package middleware

import (
	"context"
	"fmt"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

type RateLimiter struct {
	redis *redis.Client
}

/*
Create new rate limiter

Args:

	redis (*redis.Client): Redis client

Returns:

	*RateLimiter: Initialized rate limiter
*/
func NewRateLimiter(redis *redis.Client) *RateLimiter {
	return &RateLimiter{
		redis: redis,
	}
}

/*
Rate limit middleware

Args:

	maxRequests (int): Maximum requests allowed
	window (time.Duration): Time window for rate limiting

Returns:

	429: If rate limit exceeded

Tracks requests by IP address in Redis
*/
func (r *RateLimiter) Limit(maxRequests int, window time.Duration) fiber.Handler {
	return func(c fiber.Ctx) error {
		ip := c.IP()
		key := fmt.Sprintf("rate_limit:%s", ip)
		ctx := context.Background()

		// Increment counter
		count, err := r.redis.Incr(ctx, key).Result()
		if err != nil {
			// If Redis fails, allow the request (fail open)
			return c.Next()
		}

		// Set expiry on first request
		if count == 1 {
			if err := r.redis.Expire(ctx, key, window).Err(); err != nil {
				// The counter has no window, and a counter without one is a
				// lockout nothing ends: the client that tripped it is refused
				// for as long as the key lives, and the key lives forever. The
				// store has failed halfway through the request, so this takes
				// the same direction the Incr failure above takes — drop the
				// count and serve the request.
				r.redis.Del(ctx, key)
				return c.Next()
			}
		}

		// Check if limit exceeded
		if count > int64(maxRequests) {
			// Get TTL for Retry-After header. go-redis reports -1 for a key
			// with no expiry and -2 for a key that is not there, and a client
			// cannot wait a negative number of seconds: the floor is zero, so
			// the header always describes a delay it could obey. (The sentinels
			// are raw nanoseconds, so they truncate to zero on their own today;
			// the floor is what keeps that true if the units ever change.)
			ttl, err := r.redis.TTL(ctx, key).Result()
			if err != nil || ttl < 0 {
				ttl = 0
			}
			c.Set("Retry-After", fmt.Sprintf("%d", int(ttl.Seconds())))

			return c.Status(fiber.StatusTooManyRequests).JSON(fiber.Map{
				"error":   "rate_limit_exceeded",
				"message": fmt.Sprintf("Rate limit exceeded. Maximum %d requests per %v.", maxRequests, window),
			})
		}

		// Add rate limit headers
		c.Set("X-RateLimit-Limit", fmt.Sprintf("%d", maxRequests))
		c.Set("X-RateLimit-Remaining", fmt.Sprintf("%d", maxRequests-int(count)))

		return c.Next()
	}
}

/*
Auth endpoint rate limiter

Stricter limits for authentication endpoints
*/
func (r *RateLimiter) AuthLimit() fiber.Handler {
	return r.Limit(10, time.Minute)
}
