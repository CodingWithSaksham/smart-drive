-- +goose Up
-- When the sweep may try a failed delete again. Separate from delete_after, which
-- also decides whether an upload can still be confirmed.
ALTER TABLE cover_objects ADD COLUMN IF NOT EXISTS retry_after timestamptz;

-- +goose Down
ALTER TABLE cover_objects DROP COLUMN IF EXISTS retry_after;
