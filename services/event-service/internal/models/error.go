package models

// ErrorResponse is the error body every event-service route returns. It mirrors
// auth-service's type of the same name so the two services answer with one
// shape; Message is omitted when empty, which keeps code-only errors such as
// {"error":"event_not_found"} byte-identical to what the routes returned before
// this type existed.
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}
