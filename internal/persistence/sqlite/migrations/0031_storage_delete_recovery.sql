-- Retain blob identity until physical deletion succeeds. Project deletion is
-- already blocked until its supported lifecycle can include external bytes.
CREATE TABLE storage_delete_recovery (
    project_id TEXT NOT NULL,
    blob_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, blob_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);
