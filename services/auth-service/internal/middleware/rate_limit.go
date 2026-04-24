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
			r.redis.Expire(ctx, key, window)
		}

		// Check if limit exceeded
		if count > int64(maxRequests) {
			// Get TTL for Retry-After header
			ttl, _ := r.redis.TTL(ctx, key).Result()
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

/*
General API rate limiter

Standard limits for general endpoints
*/
func (r *RateLimiter) APILimit() fiber.Handler {
	return r.Limit(100, time.Minute)
}
