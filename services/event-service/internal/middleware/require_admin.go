package middleware

import (
	"log"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/utils"

	"github.com/gofiber/fiber/v3"
)

// RequireAdmin refuses a request whose caller is not an administrator.
//
// It is the whole of this service's authorization boundary. A route registered
// behind it is reachable only by an account auth-service marked admin, and a
// route not registered behind it is reachable by any authenticated caller —
// there is deliberately no second check underneath, since the service methods
// behind these routes take no caller and decide nothing about who may call them.
// That makes the route table the single place the rule lives, and it makes a
// write route registered without this middleware a hole rather than a
// belt-and-braces omission; tests/smoke pins the routes that carry it for
// exactly that reason.
//
// It reads the decision JWT left in the context rather than the claim itself, so
// the one comparison the platform's RBAC turns on happens once, where the token
// was verified, and no layer downstream can answer the question with a different
// test.
func RequireAdmin() fiber.Handler {
	return func(c fiber.Ctx) error {
		admin, ok := c.Locals("is_admin").(bool)
		if !ok {
			// JWT is what sets this, so a missing local is a wiring failure
			// rather than a statement about the caller: the route is not behind
			// the token verifier. It is logged because nothing else would say
			// so — the response deliberately reports it as an ordinary missing
			// credential, and a wrong route registration is not something a
			// client can fix.
			log.Printf("require_admin: no role in the request context: the route is not behind the token verifier")
			return utils.UnauthorizedError(c, "authentication is required")
		}

		if !admin {
			// 403, not 401, and deliberately not logged. The token is valid and
			// names a real user who is simply not allowed, so there is nothing
			// for an operator to look at — and this is the ordinary answer to
			// every write an ordinary user attempts, which is a rate a log line
			// per request should not be spent on.
			//
			// A client answering 401 would send the user to authenticate again,
			// which cannot change this answer: the credential was never the
			// problem.
			return utils.ForbiddenError(c, "administrator role required")
		}

		return c.Next()
	}
}
