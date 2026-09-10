package utils

import (
	"github.com/creative-computing-society/smartdrive/services/auth-service/internal/models"

	"github.com/gofiber/fiber/v3"
)

/*
SuccessResponse sends success response with data

Args:

	c (*fiber.Ctx): Fiber context
	statusCode (int): HTTP status code
	data (interface{}): Response data

Returns:

	error: Fiber error if response fails
*/
func SuccessResponse(c fiber.Ctx, statusCode int, data any) error {
	return c.Status(statusCode).JSON(data)
}

/*
ErrorResponse sends error response

Args:

	c (*fiber.Ctx): Fiber context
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

	c (*fiber.Ctx): Fiber context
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

	c (*fiber.Ctx): Fiber context
	message (string): Error message

Returns:

	error: Fiber error if response fails
*/
func UnauthorizedError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusUnauthorized, "unauthorized", message)
}

/*
InternalError sends internal server error response

Args:

	c (*fiber.Ctx): Fiber context
	message (string): Error message

Returns:

	error: Fiber error if response fails
*/
func InternalError(c fiber.Ctx, message string) error {
	return ErrorResponse(c, fiber.StatusInternalServerError, "internal_error", message)
}
