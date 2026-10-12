package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"github.com/creative-computing-society/smartdrive/services/event-service/internal/interfaces"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/models"
	"github.com/creative-computing-society/smartdrive/services/event-service/internal/repository"
	"github.com/gofiber/fiber/v3"
)

// EventHandler owns HTTP behavior; persistence stays in repositories.
type EventHandler struct{ events interfaces.EventRepository }

func NewEventHandler(events interfaces.EventRepository) *EventHandler {
	return &EventHandler{events: events}
}

func (h *EventHandler) List(c fiber.Ctx) error {
	events, err := h.events.List(c.Context())
	if err != nil {
		return serverError(c, "list events", err)
	}
	return c.JSON(events)
}

// Create accepts either {"event_name":"..."} or a JSON string.
func (h *EventHandler) Create(c fiber.Ctx) error {
	name, err := eventNameFromBody(c.Body())
	if err != nil {
		log.Printf("create event: invalid request: %v", err)
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "invalid event name", "message": err.Error()})
	}
	if _, err := h.events.FindByName(c.Context(), name); err == nil {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": "event_exists", "message": "event already exists"})
	} else if !errors.Is(err, repository.ErrEventNotFound) {
		return serverError(c, "check event existence", err)
	}
	event := &models.Event{EventName: name, PhotoCount: 0}
	if err := h.events.Create(c.Context(), event); err != nil {
		return serverError(c, "create event", err)
	}
	return c.Status(fiber.StatusCreated).JSON(event)
}

func (h *EventHandler) Get(c fiber.Ctx) error {
	event, err := h.events.FindByName(c.Context(), c.Params("eventName"))
	if errors.Is(err, repository.ErrEventNotFound) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "event_not_found"})
	}
	if err != nil {
		return serverError(c, "get event", err)
	}
	return c.JSON(event)
}

// UploadLinks validates a batch and returns placeholder cloud links.
func (h *EventHandler) UploadLinks(c fiber.Ctx) error {
	eventName := strings.TrimSpace(c.Query("event_name"))
	count, err := strconv.Atoi(c.Query("count"))
	if eventName == "" || err != nil || count < 1 || count > 100 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"error": "event_name and count (1-100) are required"})
	}
	if _, err := h.events.FindByName(c.Context(), eventName); errors.Is(err, repository.ErrEventNotFound) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{"error": "event_not_found"})
	} else if err != nil {
		return serverError(c, "check upload event", err)
	}
	links := make([]string, count)
	for i := range links {
		links[i] = fmt.Sprintf("upload-placeholder-%d", i+1)
	}
	return c.JSON(fiber.Map{"batch_id": base64.StdEncoding.EncodeToString([]byte(eventName)), "upload_links": links})
}

func eventNameFromBody(body []byte) (string, error) {
	var request struct {
		EventName string `json:"event_name"`
	}
	if err := json.Unmarshal(body, &request); err == nil && strings.TrimSpace(request.EventName) != "" {
		return strings.TrimSpace(request.EventName), nil
	}
	var name string
	if err := json.Unmarshal(body, &name); err == nil && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name), nil
	}
	return "", errors.New("event_name must be a non-empty string")
}

func serverError(c fiber.Ctx, operation string, err error) error {
	log.Printf("%s: %v", operation, err)
	return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{"error": "internal_error", "message": err.Error()})
}
