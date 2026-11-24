-- The schema AutoMigrate built before goose, captured from a real run with
-- pg_dump. Every statement is IF NOT EXISTS so a database AutoMigrate already
-- built adopts this version without changing anything.

-- +goose Up
CREATE TABLE IF NOT EXISTS events (
    id uuid NOT NULL,
    owner_id uuid NOT NULL,
    name character varying(200) NOT NULL,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    CONSTRAINT events_pkey PRIMARY KEY (id)
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_events_name ON events USING btree (name);
CREATE INDEX IF NOT EXISTS idx_events_owner_id ON events USING btree (owner_id);

CREATE TABLE IF NOT EXISTS photos (
    id uuid NOT NULL,
    event_id uuid NOT NULL,
    bucket character varying(255) NOT NULL,
    object_key text NOT NULL,
    thumbnail_key text,
    status character varying(20) DEFAULT 'pending' NOT NULL,
    job_key text,
    failure_code text,
    faces_detected bigint DEFAULT 0 NOT NULL,
    queued_at timestamp with time zone,
    completed_at timestamp with time zone,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    CONSTRAINT photos_pkey PRIMARY KEY (id),
    CONSTRAINT chk_photos_status CHECK (status IN ('pending', 'uploaded', 'queued', 'completed', 'failed')),
    CONSTRAINT fk_photos_event FOREIGN KEY (event_id) REFERENCES events (id) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_photos_event_id ON photos USING btree (event_id);
CREATE INDEX IF NOT EXISTS idx_photos_job_key ON photos USING btree (job_key);
-- The reconciler's sweep: it only ever looks for photos left at 'uploaded'.
CREATE INDEX IF NOT EXISTS idx_photos_reconcile_sweep ON photos USING btree (updated_at) WHERE status = 'uploaded';

CREATE TABLE IF NOT EXISTS photo_faces (
    id uuid NOT NULL,
    photo_id uuid NOT NULL,
    event_id uuid NOT NULL,
    user_id uuid NOT NULL,
    distance numeric NOT NULL,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    CONSTRAINT photo_faces_pkey PRIMARY KEY (id),
    CONSTRAINT fk_photo_faces_event FOREIGN KEY (event_id) REFERENCES events (id) ON UPDATE CASCADE ON DELETE CASCADE,
    CONSTRAINT fk_photo_faces_photo FOREIGN KEY (photo_id) REFERENCES photos (id) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_photo_face_user ON photo_faces USING btree (photo_id, user_id);
CREATE INDEX IF NOT EXISTS idx_photo_faces_event_id ON photo_faces USING btree (event_id);
CREATE INDEX IF NOT EXISTS idx_photo_faces_user_id ON photo_faces USING btree (user_id);

CREATE TABLE IF NOT EXISTS processed_results (
    job_key text NOT NULL,
    photo_id uuid NOT NULL,
    processed_at timestamp with time zone NOT NULL,
    recorded_at timestamp with time zone,
    applied_at timestamp with time zone,
    CONSTRAINT processed_results_pkey PRIMARY KEY (job_key),
    CONSTRAINT fk_processed_results_photo FOREIGN KEY (photo_id) REFERENCES photos (id) ON UPDATE CASCADE ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS idx_processed_results_photo_id ON processed_results USING btree (photo_id);

-- +goose Down
DROP TABLE IF EXISTS processed_results;
DROP TABLE IF EXISTS photo_faces;
DROP TABLE IF EXISTS photos;
DROP TABLE IF EXISTS events;
