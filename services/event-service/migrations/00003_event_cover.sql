-- +goose Up
-- Where an event's confirmed cover image is stored. '' marks an event with no
-- cover, which is what every existing row reads as.
ALTER TABLE events
    ADD COLUMN IF NOT EXISTS cover_bucket text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS cover_key text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE events
    DROP COLUMN IF EXISTS cover_key,
    DROP COLUMN IF EXISTS cover_bucket;
