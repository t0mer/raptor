-- Per-user ownership of schedules. Existing schedules keep an empty owner
-- (accessible only by admins).

ALTER TABLE schedules ADD COLUMN user_id TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_schedules_user ON schedules (user_id);
