package middleware

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"

	"github.com/redis/go-redis/v9"
)

type JWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}

type jwksResponse struct {
	Keys []JWK `json:"keys"`
}

type JWKSStore struct {
	client *redis.Client
	key    string
}

func NewJWKSStore(redisURL, key string) (*JWKSStore, error) {
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse Redis URL: %w", err)
	}
	return &JWKSStore{client: redis.NewClient(options), key: key}, nil
}

func (s *JWKSStore) Close() error {
	return s.client.Close()
}

func (s *JWKSStore) Sync(ctx context.Context, jwksURL string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return fmt.Errorf("create JWKS request: %w", err)
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("fetch JWKS: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch JWKS: unexpected status %s", response.Status)
	}

	var document jwksResponse
	if err := json.NewDecoder(response.Body).Decode(&document); err != nil {
		return fmt.Errorf("decode JWKS: %w", err)
	}
	if len(document.Keys) == 0 {
		return fmt.Errorf("JWKS contains no keys")
	}

	if err := s.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("connect to Redis: %w", err)
	}

	values := make(map[string]interface{}, len(document.Keys))
	for _, key := range document.Keys {
		if key.Kty != "RSA" || key.Alg != "RS256" || key.Kid == "" || key.N == "" || key.E == "" {
			return fmt.Errorf("JWKS contains an invalid RS256 key")
		}
		encoded, err := json.Marshal(key)
		if err != nil {
			return fmt.Errorf("encode JWKS key %q: %w", key.Kid, err)
		}
		values[key.Kid] = encoded
	}

	if err := s.client.Del(ctx, s.key).Err(); err != nil {
		return fmt.Errorf("clear cached JWKS: %w", err)
	}
	if err := s.client.HSet(ctx, s.key, values).Err(); err != nil {
		return fmt.Errorf("cache JWKS: %w", err)
	}
	return nil
}

func (s *JWKSStore) PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	var encoded string
	if kid != "" {
		value, err := s.client.HGet(ctx, s.key, kid).Result()
		if err != nil {
			return nil, fmt.Errorf("read JWKS key %q: %w", kid, err)
		}
		encoded = value
	} else {
		values, err := s.client.HGetAll(ctx, s.key).Result()
		if err != nil {
			return nil, fmt.Errorf("read cached JWKS: %w", err)
		}
		if len(values) != 1 {
			return nil, fmt.Errorf("token has no kid and cached JWKS has %d keys", len(values))
		}
		for _, value := range values {
			encoded = value
		}
	}

	var key JWK
	if err := json.Unmarshal([]byte(encoded), &key); err != nil {
		return nil, fmt.Errorf("decode cached JWKS key: %w", err)
	}

	n, err := decodeBase64URL(key.N)
	if err != nil {
		return nil, fmt.Errorf("decode modulus: %w", err)
	}
	e, err := decodeBase64URL(key.E)
	if err != nil {
		return nil, fmt.Errorf("decode exponent: %w", err)
	}
	return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, nil
}

func decodeBase64URL(value string) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(value)
	}
	return decoded, err
}
