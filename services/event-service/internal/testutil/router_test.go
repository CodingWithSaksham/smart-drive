package testutil_test

import (
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/testutil"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

// TestARouteBehindRouterDepsAuthenticatesATokenThisPackageMints is the property
// the whole file is about: a RouterDeps-built router has to be reachable.
//
// It is not a test of the middleware, which has its own beside it. It is a test
// of the double the middleware is handed here, and it is here because that
// double was unusable in a way nothing noticed: its zero value answered a typed
// nil *rsa.PublicKey with a nil error, so the verifier type-asserted the nil,
// handed it to rsa.VerifyPKCS1v15, and panicked inside crypto/rsa. Recover
// turned that into a 500, which is what every authenticated request through
// RouterDeps used to get.
//
// The status is the assertion, and 200 is the only one that proves anything: a
// route under /v1 answers only after the middleware has verified the signature
// and recorded the subject the handler then reads back, so reaching the handler
// is the whole of "this request authenticated".
func TestARouteBehindRouterDepsAuthenticatesATokenThisPackageMints(t *testing.T) {
	router := testutil.Router(t)
	request := httptest.NewRequest(http.MethodGet, "/v1/", nil)
	// A uuid, because that is what the subject is: the handlers parse it back
	// into one, and a subject of any other shape would be refused by the handler
	// and read here as a failure to authenticate.
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+testutil.AccessToken(t, uuid.NewString()))

	resp, err := router.Test(request, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/ with a token: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Named separately because it is the failure this test was written for: a
	// panic on the way through the keyfunc surfaces here and nowhere else, and
	// "the router broke" and "the router refused" are not the same bug.
	if resp.StatusCode == fiber.StatusInternalServerError {
		t.Fatal("the router recovered a panic from the keyfunc and answered 500, so nothing can authenticate through RouterDeps")
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("GET /v1/ with a valid token = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
}

// TestARouteBehindRouterDepsRefusesATokenSignedElsewhere is what keeps the test
// above from passing on a store that would accept anything.
//
// A fake that returned success for every lookup would satisfy "not a 500" and
// would prove nothing, so this pins the other side of the same key: a token
// minted by a different key is verified and rejected. It goes through the same
// keyfunc, which is the code path that used to panic — so a return to a nil key
// fails here as a 500 rather than as a 401.
func TestARouteBehindRouterDepsRefusesATokenSignedElsewhere(t *testing.T) {
	stranger, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate a key of the test's own: %v", err)
	}

	claims := middleware.Claims{
		UserID:    uuid.NewString(),
		TokenType: "access",
		RegisteredClaims: jwt.RegisteredClaims{
			IssuedAt:  jwt.NewNumericDate(time.Now()),
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signed, err := token.SignedString(stranger)
	if err != nil {
		t.Fatalf("sign a token with the test's own key: %v", err)
	}

	router := testutil.Router(t)
	request := httptest.NewRequest(http.MethodGet, "/v1/", nil)
	request.Header.Set(fiber.HeaderAuthorization, "Bearer "+signed)

	resp, err := router.Test(request, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("GET /v1/ with a foreign token: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("GET /v1/ with a token signed by another key = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}
}
