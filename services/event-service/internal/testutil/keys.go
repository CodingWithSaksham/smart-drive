package testutil

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"

	"github.com/golang-jwt/jwt/v5"
)

// FakeKeyStore stands in for the key store the JWT middleware verifies tokens
// against.
//
// Its zero value verifies tokens this package mints. That is the whole point of
// it: what a caller wants is a request that authenticates and reaches the route
// behind the middleware, and a store that answered a nil key — the value this
// held before it minted anything — panicked the verifier inside crypto/rsa
// rather than refusing the token, so every request through a RouterDeps-built
// router came back 500.
//
// It records nothing. Which key a kid selects, and what the middleware does when
// a lookup fails, are the subject of their own tests beside the middleware.
type FakeKeyStore struct {
	// Key overrides the key the store answers with, for a test that wants a
	// lookup to succeed against a key of its own making — one that does not
	// verify the tokens this package mints.
	Key *rsa.PublicKey
	Err error
}

var _ interfaces.KeyStore = (*FakeKeyStore)(nil)

func (f *FakeKeyStore) PublicKey(_ context.Context, _ string) (*rsa.PublicKey, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	if f.Key != nil {
		return f.Key, nil
	}
	return fakeKeyPair().Public().(*rsa.PublicKey), nil
}

// fakeKeyPair is the key pair FakeKeyStore verifies against and AccessToken
// signs with, generated once per test binary and only when something asks for
// it.
//
// Lazy rather than at package init: generating an RSA key costs more than
// everything else this package does put together, and most tests that import it
// never authenticate a request.
var fakeKeyPair = sync.OnceValue(func() *rsa.PrivateKey {
	// 2048 bits, the size auth-service mints with. A shorter key would sign and
	// verify here while proving nothing about the tokens the real issuer
	// produces.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		// crypto/rand does not fail on any platform this service runs on, and
		// there is no honest recovery: returning the error would put a caller
		// back on the nil key this exists to remove.
		panic(fmt.Sprintf("testutil: generate the fake signing key: %v", err))
	}
	return key
})

// AccessToken mints an access token of the shape auth-service issues, signed
// with the key FakeKeyStore's zero value verifies against.
//
// It carries no role, which is what auth-service mints for every account that is
// not an administrator — so this is the ordinary user's token, and the one every
// write route has to refuse. A test that needs an administrator says
// AccessTokenWithRole.
//
// It reuses middleware.Claims rather than restating the payload: a field the
// service reads that a test did not set would otherwise be a difference between
// the two, and a test would pass on a token-shaped thing the real issuer never
// produces.
func AccessToken(t *testing.T, userID string) string {
	t.Helper()

	return AccessTokenWithRole(t, userID, "")
}

// AccessTokenWithRole mints the same token carrying a role claim.
//
// The role is written verbatim rather than checked against the two values
// auth-service issues, because the tokens a test wants are sometimes ones it
// never would: a role nobody recognises, a capitalised one, anything that is not
// exactly the administrator string. Those are the cases the service has to fail
// closed on, and a helper that refused to mint them would put them out of reach.
func AccessTokenWithRole(t *testing.T, userID, role string) string {
	t.Helper()

	claims := middleware.Claims{
		UserID:    userID,
		Role:      role,
		TokenType: "access",
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	// The fake store answers whatever kid it is asked for, so this only has to
	// be present rather than match anything.
	token.Header["kid"] = "testutil-kid"

	signed, err := token.SignedString(fakeKeyPair())
	if err != nil {
		t.Fatalf("sign a test token: %v", err)
	}
	return signed
}

// FakeKeyCounter reports a fixed number of cached keys, which is the one
// readiness check that is not a ping.
//
// It is not declared against an interface here on purpose: handlers declares its
// own unexported one for this question, and a value with the method satisfies it
// without either package naming the other's type.
type FakeKeyCounter struct {
	Cached int
	Err    error
}

func (f FakeKeyCounter) KeysCached(_ context.Context) (int, error) { return f.Cached, f.Err }

// JWKS renders the document a key endpoint publishes, with key as its only entry
// under kid.
//
// It is a rendered document — the peer's wire shape — rather than one of this
// tree's structs, which is exactly why there is one builder for it: a field the
// peer starts or stops publishing is a single line here, where a copy per test
// would be a change applied to whichever one the fetch test happened to be
// written from, with the others left proving the old shape.
//
// What a caller keeps is the policy it is building for: which kid, and why that
// kid. The smoke stub's is unique per run for a reason of its own, and that
// reasoning belongs at the stub rather than here.
func JWKS(kid string, key *rsa.PublicKey) map[string]any {
	return map[string]any{
		"keys": []map[string]string{{
			"kty": "RSA",
			"use": "sig",
			"kid": kid,
			"alg": "RS256",
			"N":   base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"E":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
		}},
	}
}
