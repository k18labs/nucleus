CREATE TABLE secret_key_rotation (
    slot smallint PRIMARY KEY CHECK (slot = 1),
    from_key_id text NOT NULL CHECK (length(from_key_id) BETWEEN 1 AND 64),
    to_key_id text NOT NULL CHECK (length(to_key_id) BETWEEN 1 AND 64),
    started_at timestamptz NOT NULL,
    completed_at timestamptz,
    processed_versions bigint NOT NULL DEFAULT 0 CHECK (processed_versions >= 0),
    CHECK (from_key_id <> to_key_id)
);
