package handlers

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisCache mirrors auth-service/internal/handlers/cache.go and keeps cache
// access behind a narrow interface for handlers and unit tests.
type RedisCache struct{ client *redis.Client }

func NewRedisCache(client *redis.Client) *RedisCache { return &RedisCache{client: client} }

func (r *RedisCache) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	return r.client.Set(ctx, key, value, ttl).Err()
}

func (r *RedisCache) Get(ctx context.Context, key string) ([]byte, error) {
	return r.client.Get(ctx, key).Bytes()
}

func (r *RedisCache) Del(ctx context.Context, key string) error { return r.client.Del(ctx, key).Err() }
