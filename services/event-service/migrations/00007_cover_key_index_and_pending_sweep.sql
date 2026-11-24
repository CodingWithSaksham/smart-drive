-- +goose Up
-- Finding the event that owns a cover key otherwise scans every event; events
-- without a cover hold '' and are left out.
CREATE INDEX IF NOT EXISTS idx_events_cover_key ON events USING btree (cover_key) WHERE cover_key <> '';
-- The reconciler's sweep of pending photos, oldest first, as
-- idx_photos_reconcile_sweep does for uploaded ones.
CREATE INDEX IF NOT EXISTS idx_photos_pending_sweep ON photos USING btree (updated_at) WHERE status = 'pending';

-- +goose Down
DROP INDEX IF EXISTS idx_photos_pending_sweep;
DROP INDEX IF EXISTS idx_events_cover_key;
