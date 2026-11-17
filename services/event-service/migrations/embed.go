// Package migrations holds the event-service schema history as goose SQL files.
//
// Each change is the next numbered file, 000NN_<snake_name>.sql, with a
// `-- +goose Up` and a `-- +goose Down` section. They are embedded so the binary
// carries its own schema and a deployment has no files to ship beside it.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
