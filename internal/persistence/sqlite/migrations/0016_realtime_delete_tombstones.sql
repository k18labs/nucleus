CREATE TABLE record_tombstones (
    project_id TEXT NOT NULL,
    collection_id TEXT NOT NULL,
    record_id TEXT NOT NULL,
    record_version INTEGER NOT NULL CHECK (typeof(record_version) = 'integer' AND record_version > 0),
    data_json TEXT NOT NULL,
    deleted_at TEXT NOT NULL,
    PRIMARY KEY (project_id, collection_id, record_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX record_tombstones_retention ON record_tombstones(project_id, deleted_at);
