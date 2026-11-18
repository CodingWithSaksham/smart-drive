-- +goose Up
ALTER TABLE photos ADD COLUMN IF NOT EXISTS checksum_signed boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE photos DROP COLUMN IF EXISTS checksum_signed;
