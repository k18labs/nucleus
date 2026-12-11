-- Retain blob identity until physical deletion succeeds. Project deletion is
-- already blocked until its supported lifecycle can include external bytes.
CREATE TABLE storage_delete_recovery (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    blob_id text NOT NULL CHECK (blob_id ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, blob_id)
);
