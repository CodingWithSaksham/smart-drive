-- SmartDrive CV Service — PostgreSQL Schema
-- Primary persistent store; Redis is the hot cache.

CREATE EXTENSION IF NOT EXISTS "uuid-ossp";

-- ── Events ───────────────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS events (
    id              TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    created_at      TIMESTAMPTZ DEFAULT NOW(),
    index_mode      TEXT DEFAULT 'person',  -- 'person' | 'timestamp' | 'both'
    status          TEXT DEFAULT 'pending', -- 'pending' | 'indexing' | 'complete' | 'failed'
    total_images    INT DEFAULT 0,
    indexed_images  INT DEFAULT 0,
    failed_images   INT DEFAULT 0,
    started_at      TIMESTAMPTZ,
    completed_at    TIMESTAMPTZ
);

-- ── Images ───────────────────────────────────────────────────────────────────

CREATE TABLE IF NOT EXISTS event_images (
    id          TEXT NOT NULL,
    event_id    TEXT NOT NULL REFERENCES events(id) ON DELETE CASCADE,
    image_url   TEXT NOT NULL,
    taken_at    TIMESTAMPTZ,              -- from EXIF; null if unavailable
    face_count  INT DEFAULT 0,
    indexed_at  TIMESTAMPTZ DEFAULT NOW(),
    PRIMARY KEY (event_id, id)
);

CREATE INDEX IF NOT EXISTS idx_event_images_event_id  ON event_images(event_id);
CREATE INDEX IF NOT EXISTS idx_event_images_taken_at  ON event_images(event_id, taken_at);
CREATE INDEX IF NOT EXISTS idx_event_images_face_count ON event_images(event_id, face_count);

-- ── User Embeddings (metadata only; actual vectors in Redis) ──────────────────

CREATE TABLE IF NOT EXISTS user_embeddings (
    user_id         TEXT PRIMARY KEY,
    model_version   TEXT NOT NULL,
    created_at      TIMESTAMPTZ DEFAULT NOW(),
    updated_at      TIMESTAMPTZ DEFAULT NOW()
);
