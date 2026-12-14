CREATE TABLE queues (
    project_id uuid NOT NULL REFERENCES projects(id),
    id uuid NOT NULL,
    name text NOT NULL CHECK (name <> ''),
    retry_policy_json jsonb NOT NULL,
    concurrency_limit integer NOT NULL CHECK (concurrency_limit >= 1),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);

CREATE TABLE schedules (
    project_id uuid NOT NULL,
    id uuid NOT NULL,
    queue_id uuid NOT NULL,
    handler text NOT NULL CHECK (handler <> ''),
    payload_json jsonb NOT NULL,
    interval_ms bigint NOT NULL CHECK (interval_ms BETWEEN 60000 AND 31536000000),
    next_run timestamptz NOT NULL,
    active boolean NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, queue_id, id),
    FOREIGN KEY (project_id, queue_id) REFERENCES queues(project_id, id)
);

CREATE TABLE jobs (
    project_id uuid NOT NULL,
    id uuid NOT NULL,
    queue_id uuid NOT NULL,
    handler text NOT NULL CHECK (handler <> ''),
    payload_json jsonb NOT NULL,
    state text NOT NULL CHECK (state IN ('pending', 'leased', 'succeeded', 'failed', 'dead_letter', 'cancelled')),
    available_at timestamptz NOT NULL,
    lease_until timestamptz,
    lease_token uuid UNIQUE,
    cancel_requested_at timestamptz CHECK (cancel_requested_at IS NULL OR state = 'leased'),
    attempts integer NOT NULL DEFAULT 0 CHECK (attempts >= 0 AND attempts <= max_attempts),
    max_attempts integer NOT NULL CHECK (max_attempts >= 1),
    idempotency_principal text,
    idempotency_key text,
    request_hash bytea,
    schedule_id uuid,
    occurrence_id text,
    result_json jsonb,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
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
            AND request_hash IS NOT NULL AND octet_length(request_hash) = 32)
    ),
    CHECK (
        (schedule_id IS NULL AND occurrence_id IS NULL)
        OR (schedule_id IS NOT NULL AND occurrence_id IS NOT NULL AND occurrence_id <> '')
    )
);

CREATE TABLE job_attempts (
    project_id uuid NOT NULL,
    id uuid NOT NULL,
    job_id uuid NOT NULL,
    attempt integer NOT NULL CHECK (attempt >= 1),
    started_at timestamptz NOT NULL,
    ended_at timestamptz,
    outcome text CHECK (outcome IN ('succeeded', 'failed', 'retry', 'expired', 'released', 'cancelled')),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, job_id, attempt),
    FOREIGN KEY (project_id, job_id) REFERENCES jobs(project_id, id),
    CHECK ((ended_at IS NULL) = (outcome IS NULL))
);

CREATE TABLE queue_claim_cursors (
    project_id uuid PRIMARY KEY NOT NULL REFERENCES projects(id),
    last_claimed_at timestamptz
);

CREATE INDEX jobs_due_idx ON jobs(project_id, available_at, id) WHERE state = 'pending';
CREATE INDEX jobs_expired_idx ON jobs(lease_until, project_id, id) WHERE state = 'leased';
CREATE INDEX jobs_queue_leases_idx ON jobs(project_id, queue_id, lease_until) WHERE state = 'leased';
CREATE INDEX jobs_dead_letters_idx ON jobs(project_id, updated_at, id) WHERE state = 'dead_letter';
CREATE INDEX schedules_due_idx ON schedules(next_run, project_id, id) WHERE active;
