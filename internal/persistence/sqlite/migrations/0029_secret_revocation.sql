ALTER TABLE secrets ADD COLUMN revoked_at TEXT;

CREATE INDEX secrets_project_active_name ON secrets(project_id, name, id)
WHERE revoked_at IS NULL;
