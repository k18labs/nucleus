CREATE TABLE outbox_sequence (
    project_id TEXT PRIMARY KEY,
    last_sequence INTEGER NOT NULL CHECK (typeof(last_sequence) = 'integer' AND last_sequence > 0),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE outbox (
    project_id TEXT NOT NULL,
    sequence INTEGER NOT NULL CHECK (typeof(sequence) = 'integer' AND sequence > 0),
    event_id TEXT NOT NULL,
    event_type TEXT NOT NULL CHECK (event_type IN ('record.created', 'record.updated', 'record.deleted')),
    collection_id TEXT NOT NULL,
    resource_id TEXT NOT NULL,
    record_version INTEGER NOT NULL CHECK (typeof(record_version) = 'integer' AND record_version > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, sequence),
    UNIQUE (project_id, event_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);

CREATE INDEX outbox_created_at ON outbox(created_at, project_id, sequence);
