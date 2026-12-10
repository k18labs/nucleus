CREATE TABLE queues (
    project_id TEXT NOT NULL REFERENCES projects(id),
    id TEXT NOT NULL,
    name TEXT NOT NULL CHECK (name <> ''),
    retry_policy_json TEXT NOT NULL CHECK (json_valid(retry_policy_json)),
    concurrency_limit INTEGER NOT NULL CHECK (typeof(concurrency_limit) = 'integer' AND concurrency_limit >= 1),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);

CREATE TABLE schedules (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    queue_id TEXT NOT NULL,
    handler TEXT NOT NULL CHECK (handler <> ''),
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    interval_ms INTEGER NOT NULL CHECK (typeof(interval_ms) = 'integer' AND interval_ms BETWEEN 60000 AND 31536000000),
    next_run TEXT NOT NULL,
    active INTEGER NOT NULL CHECK (active IN (0, 1)),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, queue_id, id),
    FOREIGN KEY (project_id, queue_id) REFERENCES queues(project_id, id)
);

CREATE TABLE jobs (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    queue_id TEXT NOT NULL,
    handler TEXT NOT NULL CHECK (handler <> ''),
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    state TEXT NOT NULL CHECK (state IN ('pending', 'leased', 'succeeded', 'failed', 'dead_letter', 'cancelled')),
    available_at TEXT NOT NULL,
    lease_until TEXT,
    lease_token TEXT UNIQUE,
    cancel_requested_at TEXT CHECK (cancel_requested_at IS NULL OR state = 'leased'),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (typeof(attempts) = 'integer' AND attempts >= 0 AND attempts <= max_attempts),
    max_attempts INTEGER NOT NULL CHECK (typeof(max_attempts) = 'integer' AND max_attempts >= 1),
    idempotency_principal TEXT,
    idempotency_key TEXT,
    request_hash BLOB,
    schedule_id TEXT,
    occurrence_id TEXT,
    result_json TEXT CHECK (result_json IS NULL OR json_valid(result_json)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, queue_id) REFERENCES queues(project_id, id),
    FOREIGN KEY (project_id, queue_id, schedule_id) REFERENCES schedules(project_id, queue_id, id),
    UNIQUE (project_id, queue_id, idempotency_principal, idempotency_key),
    UNIQUE (project_id, schedule_id, occurrence_id),
    CHECK (
        (state = 'leased' AND lease_token IS NOT NULL AND lease_until IS NOT NULL AND attempts > 0)
        OR (state <> 'leased' AND lease_token IS NULL AND lease_until IS NULL)
    ),
    CHECK (
        (idempotency_principal IS NULL AND idempotency_key IS NULL AND request_hash IS NULL)
        OR (idempotency_principal IS NOT NULL AND idempotency_principal <> ''
            AND idempotency_key IS NOT NULL AND idempotency_key <> ''
            AND request_hash IS NOT NULL AND length(request_hash) = 32 AND typeof(request_hash) = 'blob')
    ),
    CHECK (
        (schedule_id IS NULL AND occurrence_id IS NULL)
        OR (schedule_id IS NOT NULL AND occurrence_id IS NOT NULL AND occurrence_id <> '')
    )
);

CREATE TABLE job_attempts (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    job_id TEXT NOT NULL,
    attempt INTEGER NOT NULL CHECK (typeof(attempt) = 'integer' AND attempt >= 1),
    started_at TEXT NOT NULL,
    ended_at TEXT,
    outcome TEXT CHECK (outcome IN ('succeeded', 'failed', 'retry', 'expired', 'released', 'cancelled')),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, job_id, attempt),
    FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id),
    CHECK ((ended_at IS NULL) = (outcome IS NULL))
);

CREATE TABLE queue_claim_cursors (
    project_id TEXT PRIMARY KEY NOT NULL REFERENCES projects(id),
    last_claimed_at TEXT
);

CREATE INDEX jobs_due_idx ON jobs(project_id, available_at, id) WHERE state = 'pending';
CREATE INDEX jobs_expired_idx ON jobs(lease_until, project_id, id) WHERE state = 'leased';
CREATE INDEX jobs_queue_leases_idx ON jobs(project_id, queue_id, lease_until) WHERE state = 'leased';
CREATE INDEX jobs_dead_letters_idx ON jobs(project_id, updated_at, id) WHERE state = 'dead_letter';
CREATE INDEX schedules_due_idx ON schedules(next_run, project_id, id) WHERE active = 1;
