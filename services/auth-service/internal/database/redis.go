package database

import (
	"context"
	"fmt"

	"github.com/redis/go-redis/v9"
)

/*
Connect to Redis

Args:

	redisURL (string): Redis connection string

Returns:

	*redis.Client: Redis client
	error: Connection error if failed
*/
func NewRedisClient(redisURL string) (*redis.Client, error) {
	opts, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse redis URL: %w", err)
	}

	client := redis.NewClient(opts)

	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("failed to ping redis: %w", err)
	}

	return client, nil
}
