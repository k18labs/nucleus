CREATE TABLE outbox_replay_checkpoints (
    project_id TEXT PRIMARY KEY,
    sequence INTEGER NOT NULL CHECK (typeof(sequence) = 'integer' AND sequence >= 0),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE outbox_replay_checkpoint_context (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    source_schema_version INTEGER NOT NULL CHECK (typeof(source_schema_version) = 'integer' AND source_schema_version >= 0),
    recorded_at TEXT NOT NULL
);
