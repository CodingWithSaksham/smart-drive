package service

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
)

// JWK is the JSON representation stored in Redis for one signing key.
type JWK struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
}
type jwksDocument struct {
	Keys []JWK `json:"keys"`
}

// JWKSService fetches auth-service keys and caches them in Redis. The fallback
// is the same development key exposed by auth-service's jwks.sample.json.
type JWKSService struct {
	redis *redis.Client
	key   string
}

func NewJWKSService(redisClient *redis.Client, redisKey string) *JWKSService {
	return &JWKSService{redis: redisClient, key: redisKey}
}

// NewJWKSServiceFromURL creates the service-owned Redis connection used by
// middleware.JWKSStore. Keeping URL parsing here prevents the middleware from
// duplicating JWKS infrastructure setup.
func NewJWKSServiceFromURL(redisURL, redisKey string) (*JWKSService, error) {
	options, err := redis.ParseURL(redisURL)
	if err != nil {
		return nil, fmt.Errorf("parse Redis URL: %w", err)
	}
	return NewJWKSService(redis.NewClient(options), redisKey), nil
}

// Close releases the Redis connection owned by this service.
func (s *JWKSService) Close() error { return s.redis.Close() }

func (s *JWKSService) Sync(ctx context.Context, endpoint string) error {
	document, err := fetch(ctx, endpoint)
	if err != nil {
		if !localFallbackEnabled() {
			return fmt.Errorf("fetch JWKS: %w", err)
		}
		document = fallbackJWKS()
	}
	if len(document.Keys) == 0 {
		return fmt.Errorf("JWKS contains no keys")
	}
	if err := s.redis.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("connect to Redis: %w", err)
	}
	values := make(map[string]any, len(document.Keys))
	for _, key := range document.Keys {
		if key.Kty != "RSA" || key.Alg != "RS256" || key.Kid == "" || key.N == "" || key.E == "" {
			return fmt.Errorf("JWKS contains an invalid RS256 key")
		}
		encoded, marshalErr := json.Marshal(key)
		if marshalErr != nil {
			return marshalErr
		}
		values[key.Kid] = encoded
	}
	// Build the replacement under a temporary key first. RENAME atomically
	// replaces the old hash, so readers always see either the old complete JWKS
	// or the new complete JWKS; there is no delete-then-create gap.
	temporaryKey := fmt.Sprintf("%s:replacement:%d", s.key, time.Now().UnixNano())
	if _, err := s.redis.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HSet(ctx, temporaryKey, values)
		pipe.Rename(ctx, temporaryKey, s.key)
		return nil
	}); err != nil {
		// The temporary key is unique and is safe to clean up if EXEC failed.
		_ = s.redis.Del(ctx, temporaryKey).Err()
		return fmt.Errorf("replace cached JWKS: %w", err)
	}
	return nil
}

// PublicKey reads a cached key for JWS validation. Middleware keeps its own
// request behavior, while this service owns the key retrieval functionality.
func (s *JWKSService) PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	var encoded string
	if kid != "" {
		value, err := s.redis.HGet(ctx, s.key, kid).Result()
		if err != nil {
			return nil, fmt.Errorf("read JWKS key %q: %w", kid, err)
		}
		encoded = value
	} else {
		values, err := s.redis.HGetAll(ctx, s.key).Result()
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

func (s *JWKSService) ValidateJWS(ctx context.Context, raw string) (*jwt.RegisteredClaims, error) {
	claims := &jwt.RegisteredClaims{}
	token, err := jwt.ParseWithClaims(raw, claims, func(token *jwt.Token) (any, error) {
		kid, _ := token.Header["kid"].(string)
		return s.PublicKey(ctx, kid)
	}, jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}))
	if err != nil || !token.Valid {
		return nil, fmt.Errorf("invalid JWS")
	}
	return claims, nil
}

func fetch(ctx context.Context, endpoint string) (jwksDocument, error) {
	var doc jwksDocument
	fetchContext, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchContext, http.MethodGet, endpoint, nil)
	if err != nil {
		return doc, err
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		return doc, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return doc, fmt.Errorf("unexpected status %s", response.Status)
	}
	err = json.NewDecoder(response.Body).Decode(&doc)
	return doc, err
}

// localFallbackEnabled deliberately has no production default. A missing or
// unknown environment therefore fails closed instead of accepting sample keys.
func localFallbackEnabled() bool {
	for _, value := range []string{os.Getenv("ENVIRONMENT"), os.Getenv("ENV")} {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "dev", "development", "local":
			return true
		}
	}
	return false
}

func fallbackJWKS() jwksDocument {
	return jwksDocument{Keys: []JWK{{Kty: "RSA", Use: "sig", Kid: "smartdrive-dev-2026", Alg: "RS256", N: "1yyNS5XaGesNTorFzkzpN-TPCXT44zjLC8GgFrUYkMNd8cZeWh1FJPGBCh46nO-RHtGUYEr4XSly28xSzalEGcB6ML6FzA7AgmvGgXdwkeGVh3rMkMarWbOAt-dT-s7YVH1AWL-B2VZBs3ebpuUcw8N0DwQ03taR9dMUwf8FKICEfX4E5M_hCfcLpvxLM0QxzTbyZ4sBYjHz_M17R4uRldAmegS_uaqSLN8j-dv7o1Me5OrJQKDa8yNc5uOgvKvM-hr-FGf_cfak9QExZBz45in3CCut8_31kJWTYgTsJXNBh7KaBcWzEZc3vXC7nnzfOSpTX0cr_wqVfJDGGO_HmQ", E: "AQAB"}}}
}
