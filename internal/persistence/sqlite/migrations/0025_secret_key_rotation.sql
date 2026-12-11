CREATE TABLE secret_key_rotation (
    slot INTEGER PRIMARY KEY CHECK (slot = 1),
    from_key_id TEXT NOT NULL CHECK (length(from_key_id) BETWEEN 1 AND 64),
    to_key_id TEXT NOT NULL CHECK (length(to_key_id) BETWEEN 1 AND 64),
    started_at TEXT NOT NULL,
    completed_at TEXT,
    processed_versions INTEGER NOT NULL DEFAULT 0 CHECK (processed_versions >= 0),
    CHECK (from_key_id <> to_key_id)
);
