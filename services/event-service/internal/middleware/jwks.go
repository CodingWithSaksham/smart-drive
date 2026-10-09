package middleware

import (
	"context"
	"crypto/rsa"

	jwksservice "github.com/creative-computing-society/smartdrive/services/event-service/internal/service"
)

// JWK remains an alias for compatibility. The implementation now lives in
// internal/service/jwks_service.go rather than being duplicated here.
type JWK = jwksservice.JWK

// JWKSStore preserves the middleware-facing API while delegating all JWKS
// connection, synchronization, caching, and key parsing to JWKSService.
type JWKSStore struct {
	service *jwksservice.JWKSService
}

func NewJWKSStore(redisURL, key string) (*JWKSStore, error) {
	service, err := jwksservice.NewJWKSServiceFromURL(redisURL, key)
	if err != nil {
		return nil, err
	}
	return &JWKSStore{service: service}, nil
}

func (s *JWKSStore) Close() error {
	return s.service.Close()
}

func (s *JWKSStore) Sync(ctx context.Context, jwksURL string) error {
	return s.service.Sync(ctx, jwksURL)
}

func (s *JWKSStore) PublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	return s.service.PublicKey(ctx, kid)
}
