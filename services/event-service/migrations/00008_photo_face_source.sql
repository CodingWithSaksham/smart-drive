-- +goose Up
-- The path that wrote a match: 'result' for a forward result, 'presence' for the
-- retroactive scan. Every existing row was written by a result, hence the default.
ALTER TABLE photo_faces ADD COLUMN IF NOT EXISTS source text NOT NULL DEFAULT 'result';

-- +goose Down
ALTER TABLE photo_faces DROP COLUMN IF EXISTS source;
