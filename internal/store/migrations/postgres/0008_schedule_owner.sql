-- Per-user ownership of schedules. (PostgreSQL)

ALTER TABLE schedules ADD COLUMN user_id TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_schedules_user ON schedules (user_id);
