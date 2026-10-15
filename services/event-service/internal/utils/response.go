package utils

import (
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"

	"github.com/gofiber/fiber/v3"
)

/*
SuccessResponse sends success response with data

Args:

	c (fiber.Ctx): Fiber context
	statusCode (int): HTTP status code
	data (any): Response data

Returns:

	error: Fiber error if response fails
*/
func SuccessResponse(c fiber.Ctx, statusCode int, data any) error {
	return c.Status(statusCode).JSON(data)
}

/*
ErrorResponse sends error response

Args:

	c (fiber.Ctx): Fiber context
	statusCode (int): HTTP status code
	err (string): Error type/code
	message (string): Human-readable error message

Returns:

	error: Fiber error if response fails
*/
func ErrorResponse(c fiber.Ctx, statusCode int, err string, message string) error {
	return c.Status(statusCode).JSON(models.ErrorResponse{
		Error:   err,
		Message: message,
	})
}

/*
ValidationError sends validation error response

Args:

	c (fiber.Ctx): Fiber context
	message (string): Validation error message

Returns:

	error: Fiber error if response fails
*/
func ValidationError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusBadRequest, "validation_error", message)
}

/*
UnauthorizedError sends unauthorized error response

Args:

	c (fiber.Ctx): Fiber context
	message (string): Error message

Returns:

	error: Fiber error if response fails
*/
func UnauthorizedError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusUnauthorized, "unauthorized", message)
}

/*
ForbiddenError sends a forbidden error response

It is the answer for a caller the service has identified and refuses: the token
is valid and names a real user, and that user is not allowed to do this. That is
what separates it from UnauthorizedError, and why the two are not
interchangeable — a 401 tells a client to authenticate again, which cannot help
somebody holding a perfectly good token.

Args:

	c (fiber.Ctx): Fiber context
	message (string): Error message

Returns:

	error: Fiber error if response fails
*/
func ForbiddenError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusForbidden, "forbidden", message)
}

/*
NotFoundError sends a not-found error response

Args:

	c (fiber.Ctx): Fiber context
	code (string): Stable error code naming what was not found

Returns:

	error: Fiber error if response fails
*/
func NotFoundError(c fiber.Ctx, code string) error {
	return ErrorResponse(c, fiber.StatusNotFound, code, "")
}

/*
ConflictError sends a conflict error response

Args:

	c (fiber.Ctx): Fiber context
	code (string): Stable error code naming the conflict
	message (string): Human-readable error message

Returns:

	error: Fiber error if response fails
*/
func ConflictError(c fiber.Ctx, code, message string) error {
	return ErrorResponse(c, fiber.StatusConflict, code, message)
}

/*
ServiceUnavailableError sends a 503 for a failure of a dependency the request
needed, as opposed to a bad request or a bad credential.

Args:

	c (fiber.Ctx): Fiber context
	message (string): Error message

Returns:

	error: Fiber error if response fails
*/
func ServiceUnavailableError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusServiceUnavailable, "service_unavailable", message)
}

/*
InternalError sends internal server error response

Args:

	c (fiber.Ctx): Fiber context
	message (string): Error message

Returns:

	error: Fiber error if response fails
*/
func InternalError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusInternalServerError, "internal_error", message)
}
