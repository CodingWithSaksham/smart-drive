package handlers

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisUserCache wraps *redis.Client to implement interfaces.UserCache.
// It is the production adapter; tests use a mock instead.
type RedisUserCache struct {
	client *redis.Client
}

func NewRedisUserCache(client *redis.Client) *RedisUserCache {
	return &RedisUserCache{client: client}
}

func (r *RedisUserCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	return r.client.Set(ctx, key, val, ttl).Err()
}

func (r *RedisUserCache) Get(ctx context.Context, key string) ([]byte, error) {
	return r.client.Get(ctx, key).Bytes()
}

func (r *RedisUserCache) Del(ctx context.Context, key string) error {
	return r.client.Del(ctx, key).Err()
}
