package unit_test

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/gofiber/fiber/v3/middleware/requestid"
)

// TestAccessLogCarriesRequestID guards the ordering of two middlewares and the
// spelling of one format tag.
//
// Fiber v3's requestid middleware stores the id in the request context, not in
// Locals, so ${locals:requestid} renders an empty field forever — a log line
// that looks configured and carries nothing. The id is available as the
// ${requestid} tag, which requestid.New registers with the logger, but that
// registration has to happen before logger.New compiles its format. So both
// halves of this are silent when wrong, which is exactly the kind of thing worth
// one test.
func TestAccessLogCarriesRequestID(t *testing.T) {
	const requestID = "test-request-id"

	var logged bytes.Buffer

	app := fiber.New()
	app.Use(requestid.New())
	app.Use(logger.New(logger.Config{
		Format: "[${time}] ${requestid} ${status} - ${method} ${path} (${latency})\n",
		Stream: &logged,
	}))
	app.Get("/", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(fiber.HeaderXRequestID, requestID)

	resp, err := app.Test(req, fiber.TestConfig{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })

	line := logged.String()
	if line == "" {
		t.Fatal("the logger wrote nothing")
	}
	if !strings.Contains(line, requestID) {
		t.Errorf("access log %q does not carry the request id %q", line, requestID)
	}
}
