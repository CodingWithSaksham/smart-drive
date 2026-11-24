-- +goose Up
-- content_sha256 is the base64 SHA-256 of the file, so an upload can be
-- recognised as one the event already holds. '' marks a row that predates the
-- column, which is why the index leaves those out.
ALTER TABLE photos ADD COLUMN IF NOT EXISTS content_sha256 character varying(44) DEFAULT '' NOT NULL;
ALTER TABLE photos ADD COLUMN IF NOT EXISTS batch_id uuid;
-- A failed photo releases its hash so the same file can be uploaded again.
CREATE UNIQUE INDEX IF NOT EXISTS idx_photos_event_sha256 ON photos USING btree (event_id, content_sha256) WHERE content_sha256 <> '' AND status <> 'failed';

-- +goose Down
DROP INDEX IF EXISTS idx_photos_event_sha256;
ALTER TABLE photos DROP COLUMN IF EXISTS batch_id;
ALTER TABLE photos DROP COLUMN IF EXISTS content_sha256;
