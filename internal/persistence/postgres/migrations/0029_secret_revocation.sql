ALTER TABLE secrets ADD COLUMN revoked_at timestamptz;

CREATE INDEX secrets_project_active_name ON secrets(project_id, name, id)
WHERE revoked_at IS NULL;
