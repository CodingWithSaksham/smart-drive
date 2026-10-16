package unit_test

// Native fuzz targets for the request surface. They run in-process — the same
// handlers the route table registers, driven through Fiber's test transport
// with the service layer replaced by a stand-in — because the invariants here
// are about what the HTTP layer does with input, and neither Postgres nor Redis
// answers any of them.
//
// Each target asserts a property, not "does not crash", and each names the
// change that would break it in its comment. A target that cannot fail is worse
// than no target: it claims coverage that does not exist.
//
// `go test` runs the seed corpus under testdata/fuzz/ as ordinary tests, which
// is what CI does — `-fuzz` is opt-in and unbounded, so no CI step runs it. The
// documented bounded invocation is in README.md.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/config"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/handlers"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/middleware"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/service"
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/utils"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// fuzzConfig is the config the handlers under fuzz are assembled from. The
// signing keypair is the committed test pair, and the frontend URL is the
// origin every redirect the callback emits is pinned to.
func fuzzConfig() *config.Config {
	return &config.Config{
		App: config.AppConfig{FrontendURL: "http://frontend.test"},
		JWT: config.JWTConfig{
			PrivateKeyPath:     "../fixtures/rsa/private.pem",
			PublicKeyPath:      "../fixtures/rsa/public.pem",
			Issuer:             "smartdrive-auth-fuzz",
			Audience:           "smartdrive-fuzz",
			AccessTokenExpiry:  time.Minute,
			RefreshTokenExpiry: time.Hour,
		},
	}
}

// ─── The service stand-in ─────────────────────────────────────────────────────

// fuzzAuthService answers for interfaces.AuthServiceInterface the way the real
// service answers for input it refuses before reaching a store.
//
// It is a stand-in, not a mock: the refusals it returns are produced by the
// service's own validators, in the service's own order, so an input the real
// Register refuses with an InvalidInputError is refused with the identical
// error here. That is what makes the handler's mapping of that error
// observable from a request — the property these targets assert.
//
// Past validation it answers with the shape the real path returns on a miss (an
// unknown account, an unknown token, a Google refusal) rather than with an
// invented fault. The stores that would answer differently are absent by
// design, and a 5xx made up here would be this harness's missing database
// rather than the service's behaviour.
type fuzzAuthService struct{}

// fuzzInvalidInput is the first refusal among errs, in the order the service
// checks them. Both are evaluated eagerly, which is safe: the validators are
// pure.
func fuzzInvalidInput(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (fuzzAuthService) Register(_ context.Context, email, password string) error {
	return fuzzInvalidInput(utils.ValidateEmail(email), utils.ValidatePassword(password))
}

func (fuzzAuthService) VerifyOTP(_ context.Context, email, otp string) (*models.AuthResponse, error) {
	if err := fuzzInvalidInput(utils.ValidateEmail(email), utils.ValidateOTP(otp)); err != nil {
		return nil, err
	}
	return nil, errors.New("invalid OTP")
}

func (fuzzAuthService) ResendOTP(_ context.Context, email string) error {
	if err := utils.ValidateEmail(email); err != nil {
		return err
	}
	return errors.New("user not found")
}

func (fuzzAuthService) Login(_ context.Context, email, password string) (*models.AuthResponse, error) {
	if err := fuzzInvalidInput(utils.ValidateEmail(email), utils.ValidatePassword(password)); err != nil {
		return nil, err
	}
	return nil, errors.New("invalid email or password")
}

func (fuzzAuthService) RefreshToken(_ context.Context, _ string) (*models.AuthResponse, error) {
	return nil, errors.New("invalid refresh token")
}

func (fuzzAuthService) Logout(_ context.Context, _ string) (uuid.UUID, error) {
	return uuid.Nil, service.ErrRefreshTokenAlreadyRevoked
}

func (fuzzAuthService) GoogleOAuthLogin(_ context.Context, _ string) (*models.AuthResponse, error) {
	return nil, errors.New("failed to exchange Google code")
}

func (fuzzAuthService) CreateOAuthExchangeCode(_ context.Context, _ *models.AuthResponse, _ string) (string, error) {
	return "fuzz-exchange-code", nil
}

func (fuzzAuthService) ExchangeOAuthCode(_ context.Context, _, _ string) (*models.AuthResponse, error) {
	return nil, errors.New("oauth exchange code was not issued to this browser")
}

// ─── The harness ──────────────────────────────────────────────────────────────

// fuzzResponse is what a request produced. status is 0 when the bytes never
// reached the app at all.
type fuzzResponse struct {
	status int
	header http.Header
	body   []byte
}

// fuzzHarness drives requests against one assembled app.
type fuzzHarness struct {
	app      *fiber.App
	panicked any
	reached  bool
}

// newFuzzHarness builds the app the target drives. routes registers the routes
// under fuzz.
func newFuzzHarness(routes func(*fiber.App)) *fuzzHarness {
	h := &fuzzHarness{}

	h.app = fiber.New(fiber.Config{
		// The renderer a deployment serves: an error no handler answered itself
		// becomes the {"error","message"} envelope, so a 5xx is a 5xx and not a
		// bare Fiber default the assertions would have to know about.
		ErrorHandler: func(c fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			if e, ok := err.(*fiber.Error); ok {
				code = e.Code
			}
			return c.Status(code).JSON(fiber.Map{
				"error":   fmt.Sprintf("%d", code),
				"message": err.Error(),
			})
		},
	})

	// A panic in a handler runs on the test transport's connection goroutine,
	// where it takes the process down before the fuzz engine can save the input
	// that found it. Recovering it here records the panic so the target can fail
	// on it by value. The recovered request gets no response of its own, and
	// that is deliberate: the assertion reads the record, never a status this
	// middleware invented.
	h.app.Use(func(c fiber.Ctx) error {
		h.reached = true
		defer func() {
			if r := recover(); r != nil {
				h.panicked = r
			}
		}()
		return c.Next()
	})

	routes(h.app)
	return h
}

// do drives one request. It fails the target on a panic, and reports status 0
// for a request the transport refused to parse — those bytes never reached the
// app, so there is nothing to assert about what a handler did with them.
//
// What a request reached the app is read from the middleware above, not from
// the response: a redirect carries no content type and an empty body, so
// anything sniffed off it would call a response the callback really wrote
// "never delivered".
func (h *fuzzHarness) do(t *testing.T, req *http.Request) fuzzResponse {
	t.Helper()
	h.panicked, h.reached = nil, false

	resp, err := h.app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	// Before either early return below: a recovered panic leaves no response of
	// its own, so the paths that give up on the response are exactly the paths
	// that would swallow it.
	h.failOnPanic(t, req)
	if err != nil || !h.reached {
		return fuzzResponse{}
	}
	defer resp.Body.Close()

	body, readErr := io.ReadAll(resp.Body)
	h.failOnPanic(t, req)
	if readErr != nil {
		return fuzzResponse{}
	}
	return fuzzResponse{status: resp.StatusCode, header: resp.Header, body: body}
}

// failOnPanic fails the target if the request panicked. The record is written
// on the transport's connection goroutine and read here: app.Test's own
// channel handoff orders the two, and one iteration runs at a time — a fuzz
// worker drives its target from a single goroutine, and t.Parallel is not
// allowed inside one.
func (h *fuzzHarness) failOnPanic(t *testing.T, req *http.Request) {
	t.Helper()
	if h.panicked != nil {
		t.Fatalf("%s %s panicked: %v", req.Method, req.URL, h.panicked)
	}
}

// ─── Target A: no request body may produce a 5xx ──────────────────────────────

// fuzzErrorMarkers are strings only an internal failure writes. The status
// assertion is the primary one; this catches the other half of the same defect
// family — a body that answers 2xx or 4xx while quoting the fault underneath.
// handlers/auth_handler.go used to do exactly that, rendering a raw repository
// error into its 500 body; the constant it answers with now is what the
// "internal_error" marker would catch if a raw error came back.
var fuzzErrorMarkers = []string{
	"internal_error",
	"failed to",
	"sql:",
	"gorm",
	"redis",
	"goroutine",
	"runtime error",
	"panic",
}

// FuzzInputTakingEndpointsNeverAnswerAServerFault fuzzes every endpoint that
// takes a request body with arbitrary bytes.
//
// Invariant: a malformed request is the caller's mistake and is answered as
// one — never 5xx, and never with an internal failure quoted back. A client
// cannot tell a bug from an outage through a 500, and this service has already
// shipped one instance of it: a password over bcrypt's 72-byte limit reached
// the hasher and /v1/register answered 500, which this target reproduces from
// its corpus.
//
// Breaks if: a handler stops mapping utils.InvalidInputError to 400 (drop the
// IsInvalidInput branch in Register, Login, VerifyOTP or ResendOTP); a
// validator starts returning an error that is not an InvalidInputError for
// input a caller controls; or a handler returns an error the binder or the
// service layer produced without classifying it.
func FuzzInputTakingEndpointsNeverAnswerAServerFault(f *testing.F) {
	cfg := fuzzConfig()
	auth := handlers.NewAuthHandler(fuzzAuthService{}, nil, 0)
	oauth := handlers.NewOAuthHandler(fuzzAuthService{}, service.NewOAuthService(cfg), cfg)

	// The order is the corpus's: a seed's byte selects the endpoint it drives,
	// so an entry added here renumbers the ones after it.
	endpoints := []struct {
		path    string
		handler fiber.Handler
	}{
		{"/v1/register", auth.Register},
		{"/v1/verify-otp", auth.VerifyOTP},
		{"/v1/resend-otp", auth.ResendOTP},
		{"/v1/login", auth.Login},
		{"/v1/refresh", auth.RefreshToken},
		{"/v1/logout", auth.Logout},
		{"/v1/oauth/exchange", oauth.GoogleExchange},
	}

	h := newFuzzHarness(func(app *fiber.App) {
		for _, e := range endpoints {
			app.Add([]string{http.MethodPost}, e.path, e.handler)
		}
	})

	f.Fuzz(func(t *testing.T, which uint8, body []byte) {
		e := endpoints[int(which)%len(endpoints)]

		req := httptest.NewRequest(http.MethodPost, e.path, bytes.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)

		resp := h.do(t, req)
		if resp.status == 0 {
			return
		}

		if resp.status >= 500 {
			t.Fatalf("POST %s answered %d for body %q", e.path, resp.status, body)
		}

		lower := strings.ToLower(string(resp.body))
		for _, marker := range fuzzErrorMarkers {
			if strings.Contains(lower, marker) {
				t.Fatalf("POST %s answered %d with %q in the body for body %q",
					e.path, resp.status, marker, body)
			}
		}
	})
}

// ─── Target B: an arbitrary Authorization header is never a fault ─────────────

// fuzzUserLookup stands in for the store RequireAuth loads the user from. It
// answers with a user, so the middleware's success path is reachable by the one
// input that can legitimately take it: a token this service signed.
type fuzzUserLookup struct{}

func (fuzzUserLookup) FindByID(id uuid.UUID) (*models.User, error) {
	return &models.User{ID: id, Email: "fuzz@example.com", Role: models.RoleUser}, nil
}

// fuzzBrokenUserLookup is the same store with nothing behind it: the failure the
// middleware answers 503 for. A store error that is not ErrUserNotFound means
// the lookup never ran, and telling the caller 401 would send them to
// re-authenticate against the dependency that is already broken.
//
// It exists so the middleware's second answer is asserted rather than merely
// permitted: with a stand-in that always answers, the 503 branch is unreachable
// from here and the target would pass whatever the middleware did with a lookup
// failure. The target drives every header the corpus can hold against it, and
// the plain test below drives the one header that reaches a lookup at all.
type fuzzBrokenUserLookup struct{}

func (fuzzBrokenUserLookup) FindByID(uuid.UUID) (*models.User, error) {
	return nil, errors.New("failed to find user by id: dial tcp 10.11.12.13:5432: connect: connection refused")
}

// FuzzRequireAuthHeaderIsNeverAFault fuzzes the middleware every authenticated
// route runs with arbitrary Authorization header values, against two stores: one
// that answers and one that does not.
//
// Invariants, no panic, and the header's own answer whatever the store does: a
// header that is not a token this service signed is a 401 from the middleware's
// own checks — never a 5xx, and identically a 401 when the store behind it is
// unreachable, because a header refused before the lookup never reaches a store.
//
// The token this service did sign is the one case where the store decides, and
// it is covered by TestTheMiddlewareAnswersAStoreThatCannotAnswerWith503 below
// rather than here: the control token is minted for the run, so no seed can
// carry it and no amount of fuzzing can produce it. What that leaves this target
// asserting is the invariant that holds for every input the corpus can hold —
// which is why it is not "never 5xx" but "401, or 200 for the one token this
// service minted".
//
// Breaks if: the header parsing drops a guard (removing `len(parts) != 2` makes
// "Bearer" — one part — index past the end and panic, which is the input the
// corpus starts with); the malformed-header branches start answering 500
// instead of 401 (utils.UnauthorizedError → utils.InternalError); or a
// validation failure is allowed through to the user lookup.
func FuzzRequireAuthHeaderIsNeverAFault(f *testing.F) {
	cfg := fuzzConfig()
	jwtService, err := service.NewJWTService(cfg)
	if err != nil {
		f.Fatalf("assemble the JWT service: %v", err)
	}
	// Minted once, so every iteration can compare against it: it is the only
	// header that may be accepted, because it is the only one this service
	// signed.
	controlToken, err := jwtService.GenerateAccessToken(&models.User{
		ID:    uuid.MustParse("6b1c9a52-5b1f-4a5f-8f2f-2a4c3d5e6f70"),
		Email: "fuzz@example.com",
	})
	if err != nil {
		f.Fatalf("mint the control token: %v", err)
	}

	// Two apps over one route, differing only in the store behind the
	// middleware: the answering one is where the header's own refusals are
	// asserted, and the broken one is the only way the 503 half is reachable.
	me := func(c fiber.Ctx) error {
		return c.Status(fiber.StatusOK).JSON(fiber.Map{"ok": true})
	}
	h := newFuzzHarness(func(app *fiber.App) {
		app.Get("/v1/me", middleware.NewAuthMiddleware(jwtService, fuzzUserLookup{}).RequireAuth(), me)
	})
	hBroken := newFuzzHarness(func(app *fiber.App) {
		app.Get("/v1/me", middleware.NewAuthMiddleware(jwtService, fuzzBrokenUserLookup{}).RequireAuth(), me)
	})

	f.Fuzz(func(t *testing.T, header string) {
		// The control token is the only header that may be let through, minted
		// once above so every iteration compares against the same one.
		accepted := header == "Bearer "+controlToken

		// A fresh request per app: app.Test consumes the one it is handed.
		request := func() *http.Request {
			req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
			req.Header.Set(fiber.HeaderAuthorization, header)
			return req
		}

		resp := h.do(t, request())
		if resp.status == 0 {
			return
		}

		if resp.status == fiber.StatusOK && !accepted {
			t.Fatalf("accepted Authorization %q for a token this service never signed", header)
		}
		if accepted && resp.status != fiber.StatusOK {
			t.Fatalf("refused the access token it issued (%d): %s", resp.status, resp.body)
		}
		if !accepted && resp.status != fiber.StatusUnauthorized {
			t.Fatalf("Authorization %q answered %d, want 401: %s", header, resp.status, resp.body)
		}

		// The same header against the store that does not answer: refused
		// identically, because a header the middleware refuses never reaches a
		// store. Replacing a working store with a broken one must not turn a
		// malformed header into a fault — that would be this service reporting
		// its own dependency where the caller's input was the answer.
		brokenResp := hBroken.do(t, request())
		if brokenResp.status == 0 {
			return
		}
		if brokenResp.status != fiber.StatusUnauthorized {
			t.Fatalf("Authorization %q answered %d against a store that does not answer, want 401: %s",
				header, brokenResp.status, brokenResp.body)
		}
	})
}

// TestTheMiddlewareAnswersAStoreThatCannotAnswerWith503 drives the one header
// that reaches the user lookup — a token this service signed — against both
// stores the target above distinguishes.
//
// It is a test rather than a corpus entry because the control token is minted
// per run, so nothing in testdata/fuzz can carry one. Without it the 503 branch
// would be exercised by nothing at all, and a middleware that reverted to
// answering 401 for a lookup that never ran would pass every suite here — the
// defect the branch fixed, back with no test to notice.
func TestTheMiddlewareAnswersAStoreThatCannotAnswerWith503(t *testing.T) {
	t.Parallel()

	jwtService, err := service.NewJWTService(fuzzConfig())
	if err != nil {
		t.Fatalf("assemble the JWT service: %v", err)
	}
	token, err := jwtService.GenerateAccessToken(&models.User{ID: uuid.New(), Email: "fuzz@example.com"})
	if err != nil {
		t.Fatalf("mint the access token: %v", err)
	}

	for _, tc := range []struct {
		name   string
		lookup interfaces.UserLookup
		want   int
	}{
		{"a store that answers", fuzzUserLookup{}, fiber.StatusOK},
		{"a store that does not", fuzzBrokenUserLookup{}, fiber.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFuzzHarness(func(app *fiber.App) {
				app.Get("/v1/me", middleware.NewAuthMiddleware(jwtService, tc.lookup).RequireAuth(),
					func(c fiber.Ctx) error { return c.Status(fiber.StatusOK).JSON(fiber.Map{"ok": true}) })
			})

			req := httptest.NewRequest(http.MethodGet, "/v1/me", nil)
			req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)

			resp := h.do(t, req)
			if resp.status != tc.want {
				t.Fatalf("an access token this service signed answered %d against %s, want %d: %s",
					resp.status, tc.name, tc.want, resp.body)
			}
			// The 503 says the same thing whatever failed underneath it: the
			// code a client can branch on, and no driver text. A body that
			// carried the store's own error would hand an anonymous caller the
			// address of a database this service owns.
			if tc.want == fiber.StatusServiceUnavailable && !strings.Contains(string(resp.body), `"service_unavailable"`) {
				t.Errorf("the 503 body = %s, want the service_unavailable code", resp.body)
			}
		})
	}
}

// ─── Target C: the callback's redirect is not steerable ───────────────────────

// fuzzOAuthRecorder is fuzzAuthService with the calls the callback's ordering
// invariant is read from. A Google refusal is keyed on the code so both the
// success and the failure redirect are reachable from the corpus.
type fuzzOAuthRecorder struct {
	fuzzAuthService
	logins    int
	exchanges int
}

func (r *fuzzOAuthRecorder) reset() { r.logins, r.exchanges = 0, 0 }

func (r *fuzzOAuthRecorder) GoogleOAuthLogin(_ context.Context, code string) (*models.AuthResponse, error) {
	r.logins++
	if code == fuzzRefusedCode {
		return nil, errors.New("failed to exchange Google code: invalid_grant")
	}
	return &models.AuthResponse{
		AccessToken: "fuzz-access-token",
		User:        &models.User{ID: uuid.MustParse("6b1c9a52-5b1f-4a5f-8f2f-2a4c3d5e6f70")},
	}, nil
}

func (r *fuzzOAuthRecorder) CreateOAuthExchangeCode(_ context.Context, _ *models.AuthResponse, _ string) (string, error) {
	r.exchanges++
	return "fuzz-exchange-code", nil
}

// fuzzRefusedCode is the code the stand-in refuses, mirroring the case
// TestGoogleCallbackRedirect covers ("Google refusing the code").
const fuzzRefusedCode = "invalid_grant"

// FuzzOAuthCallbackRedirectIsPinned fuzzes the callback's query and state
// cookie with arbitrary values.
//
// Invariants: no panic; never 5xx; the response is always a redirect; the
// redirect stays on the configured frontend origin whatever the input; and the
// code exchange is reached only when the state the handler read matched the
// cookie it read and was not empty — the ordering that makes the state check a
// guard rather than a step.
//
// The redirect origin is the one worth fuzzing rather than asserting by hand:
// a hand-written case covers the inputs its author thought of, while this one
// covers every value the fuzzer reaches, and an open redirect is exactly the
// defect that a missing case hides.
//
// Breaks if: a redirect target is built from request input (replace
// cfg.App.FrontendURL with a query parameter and the corpus's
// attacker-origin seed fails); the state comparison is weakened to a prefix or
// case-insensitive match, or its `state == ""` half is dropped (both let the
// empty-state seed through to the exchange); or the state check moves after the
// exchange.
func FuzzOAuthCallbackRedirectIsPinned(f *testing.F) {
	cfg := fuzzConfig()
	frontend, err := url.Parse(cfg.App.FrontendURL)
	if err != nil {
		f.Fatalf("parse the frontend URL: %v", err)
	}

	svc := new(fuzzOAuthRecorder)
	oauth := handlers.NewOAuthHandler(svc, service.NewOAuthService(cfg), cfg)

	// The two values the handler itself reads, captured where it reads them:
	// Go's cookie writer sanitises the value it puts on the wire and the HTTP
	// parser decodes the query, so comparing against what the test sent would
	// be comparing against something the handler never saw.
	var sawState, sawCookie string
	h := newFuzzHarness(func(app *fiber.App) {
		app.Get("/v1/oauth/google/callback",
			func(c fiber.Ctx) error {
				sawState, sawCookie = c.Query("state"), c.Cookies("oauth_state")
				return c.Next()
			},
			oauth.GoogleCallback)
	})

	f.Fuzz(func(t *testing.T, code, state, cookie string) {
		svc.reset()
		sawState, sawCookie = "", ""

		req := httptest.NewRequest(http.MethodGet,
			"/v1/oauth/google/callback?"+url.Values{"code": {code}, "state": {state}}.Encode(), nil)
		req.AddCookie(&http.Cookie{Name: "oauth_state", Value: cookie})

		resp := h.do(t, req)
		if resp.status == 0 {
			return
		}

		if resp.status >= 500 {
			t.Fatalf("callback answered %d for code=%q state=%q cookie=%q", resp.status, code, state, cookie)
		}
		if resp.status < 300 || resp.status >= 400 {
			t.Fatalf("callback answered %d, want a redirect, for code=%q state=%q cookie=%q",
				resp.status, code, state, cookie)
		}

		location := resp.header.Get(fiber.HeaderLocation)
		parsed, err := url.Parse(location)
		if err != nil {
			t.Fatalf("callback redirected to %q, which is not a URL (code=%q state=%q cookie=%q)",
				location, code, state, cookie)
		}
		if parsed.Scheme != frontend.Scheme || parsed.Host != frontend.Host {
			t.Fatalf("callback redirected to %q, off the configured origin %s (code=%q state=%q cookie=%q)",
				location, cfg.App.FrontendURL, code, state, cookie)
		}

		if svc.logins > 0 && (sawState == "" || sawState != sawCookie) {
			t.Fatalf("callback reached the code exchange with state=%q against cookie=%q (sent state=%q cookie=%q)",
				sawState, sawCookie, state, cookie)
		}
	})
}
