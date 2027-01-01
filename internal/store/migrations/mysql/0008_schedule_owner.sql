-- Per-user ownership of schedules. (MySQL)

ALTER TABLE schedules ADD COLUMN user_id VARCHAR(64) NOT NULL DEFAULT '';

CREATE INDEX idx_schedules_user ON schedules (user_id);
