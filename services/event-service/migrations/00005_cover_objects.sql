-- +goose Up
-- Cover objects no event is serving: pending uploads, and rejected or replaced
-- covers waiting for the sweep. No foreign key to events, because a row has to
-- outlive its event: a link signed before the delete can still land an object.
CREATE TABLE IF NOT EXISTS cover_objects (
    id uuid PRIMARY KEY,
    event_id uuid NOT NULL,
    bucket text NOT NULL,
    object_key text NOT NULL,
    delete_after timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_cover_objects_delete_after ON cover_objects USING btree (delete_after);

-- +goose Down
DROP TABLE IF EXISTS cover_objects;
