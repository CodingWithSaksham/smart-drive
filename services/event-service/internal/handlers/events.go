package handlers

import "github.com/gofiber/fiber/v3"

func List(c fiber.Ctx) error {
	return c.JSON([]any{})
}

func Create(c fiber.Ctx) error {
	return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{
		"error":   "not_implemented",
		"message": "event creation is not implemented yet",
	})
}

func Get(c fiber.Ctx) error {
	return c.Status(fiber.StatusNotImplemented).JSON(fiber.Map{
		"error":   "not_implemented",
		"message": "event retrieval is not implemented yet",
	})
}
