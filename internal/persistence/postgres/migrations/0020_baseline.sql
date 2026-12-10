-- PostgreSQL baseline for the nucleus v0.7 logical schema, version 20.
-- A fresh PostgreSQL installation has no SQLite upgrade history to replay.

CREATE TABLE projects (
    id uuid PRIMARY KEY,
    slug text NOT NULL UNIQUE,
    name text NOT NULL,
    status text NOT NULL CHECK (status = 'active'),
    created_at timestamptz NOT NULL
);

CREATE TABLE bootstrap_tokens (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    created_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz
);

CREATE TABLE operators (
    id uuid PRIMARY KEY,
    normalized_email text NOT NULL UNIQUE,
    password_hash text NOT NULL CHECK (password_hash <> ''),
    status text NOT NULL CHECK (status IN ('active', 'disabled')),
    created_at timestamptz NOT NULL,
    platform_role text NOT NULL DEFAULT 'operator' CHECK (platform_role IN ('operator', 'auditor'))
);

CREATE TABLE bootstrap_enrollment (
    id integer PRIMARY KEY CHECK (id = 1),
    closed boolean NOT NULL
);
INSERT INTO bootstrap_enrollment (id, closed) VALUES (1, false);

CREATE FUNCTION nucleus_close_bootstrap_enrollment() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    UPDATE bootstrap_enrollment SET closed = true WHERE id = 1 AND NOT closed;
    RETURN NEW;
END;
$$;
CREATE TRIGGER bootstrap_enrollment_close AFTER INSERT ON operators
FOR EACH ROW EXECUTE FUNCTION nucleus_close_bootstrap_enrollment();

CREATE TABLE users (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    email_normalized text NOT NULL,
    password_hash text,
    verified_at timestamptz,
    status text NOT NULL CHECK (status IN ('pending', 'active', 'disabled')),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, email_normalized)
);
CREATE INDEX users_id_project ON users(id, project_id);

CREATE TABLE identities (
    project_id uuid NOT NULL,
    id uuid NOT NULL,
    user_id uuid NOT NULL,
    provider text NOT NULL,
    subject text NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, provider, subject),
    FOREIGN KEY (project_id, user_id) REFERENCES users(project_id, id) ON DELETE CASCADE
);

CREATE TABLE roles (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id text NOT NULL,
    name text NOT NULL,
    permissions_json jsonb NOT NULL,
    version bigint NOT NULL CHECK (version > 0),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);

CREATE TABLE memberships (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    principal_type text NOT NULL CHECK (principal_type IN ('operator', 'user')),
    principal_id uuid NOT NULL,
    role_id text NOT NULL,
    created_at timestamptz NOT NULL,
    operator_principal_id uuid GENERATED ALWAYS AS
        (CASE WHEN principal_type = 'operator' THEN principal_id END) STORED,
    user_principal_id uuid GENERATED ALWAYS AS
        (CASE WHEN principal_type = 'user' THEN principal_id END) STORED,
    PRIMARY KEY (project_id, principal_type, principal_id, role_id),
    FOREIGN KEY (project_id, role_id) REFERENCES roles(project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (operator_principal_id) REFERENCES operators(id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, user_principal_id) REFERENCES users(project_id, id) ON DELETE CASCADE
);
CREATE INDEX memberships_principal ON memberships(principal_type, principal_id, project_id);
CREATE INDEX memberships_project_role ON memberships(project_id, role_id, principal_type, principal_id);
CREATE INDEX memberships_operator_fk ON memberships(operator_principal_id) WHERE operator_principal_id IS NOT NULL;
CREATE INDEX memberships_user_fk ON memberships(project_id, user_principal_id) WHERE user_principal_id IS NOT NULL;

CREATE TABLE sessions (
    id uuid PRIMARY KEY,
    family_id uuid NOT NULL,
    principal_type text NOT NULL CHECK (principal_type IN ('operator', 'user')),
    principal_id uuid NOT NULL,
    project_id uuid REFERENCES projects(id) ON DELETE CASCADE,
    access_hash bytea NOT NULL UNIQUE CHECK (octet_length(access_hash) = 32),
    refresh_hash bytea NOT NULL UNIQUE CHECK (octet_length(refresh_hash) = 32),
    access_expires_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL,
    password_verified_at timestamptz,
    CHECK ((principal_type = 'operator' AND project_id IS NULL)
        OR (principal_type = 'user' AND project_id IS NOT NULL)),
    FOREIGN KEY (project_id, principal_id) REFERENCES users(project_id, id) ON DELETE CASCADE
);
CREATE INDEX sessions_principal ON sessions(principal_type, principal_id, project_id);
CREATE INDEX sessions_family ON sessions(family_id);
CREATE INDEX sessions_expiry ON sessions(expires_at);
CREATE INDEX sessions_project_id ON sessions(project_id, id)
    WHERE project_id IS NOT NULL AND principal_type = 'user';

CREATE TABLE session_refresh_tokens (
    token_hash bytea PRIMARY KEY CHECK (octet_length(token_hash) = 32),
    session_id uuid NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    family_id uuid NOT NULL,
    issued_at timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz
);
CREATE INDEX session_refresh_tokens_session ON session_refresh_tokens(session_id, issued_at);
CREATE INDEX session_refresh_tokens_expiry ON session_refresh_tokens(expires_at);

CREATE TABLE api_keys (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    prefix text NOT NULL,
    secret_hash bytea NOT NULL UNIQUE CHECK (octet_length(secret_hash) = 32),
    scopes_json jsonb NOT NULL,
    expires_at timestamptz NOT NULL,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, prefix)
);
CREATE INDEX api_keys_expiry ON api_keys(project_id, expires_at);

CREATE TABLE challenges (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    purpose text NOT NULL,
    token_hash bytea NOT NULL UNIQUE CHECK (octet_length(token_hash) = 32),
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    PRIMARY KEY (project_id, id)
);
CREATE INDEX challenges_expiry ON challenges(project_id, purpose, expires_at);

CREATE TABLE audit_events (
    id uuid PRIMARY KEY,
    project_id uuid REFERENCES projects(id) ON DELETE RESTRICT,
    actor_type text,
    actor_id text,
    action text NOT NULL CHECK (octet_length(action) BETWEEN 1 AND 64),
    target_type text NOT NULL CHECK (octet_length(target_type) BETWEEN 1 AND 32),
    target_id text NOT NULL CHECK (octet_length(target_id) BETWEEN 1 AND 64),
    outcome text NOT NULL CHECK (outcome IN ('success', 'denied', 'failure')),
    request_id text NOT NULL CHECK (octet_length(request_id) BETWEEN 1 AND 64),
    created_at timestamptz NOT NULL,
    CHECK ((actor_type IS NULL AND actor_id IS NULL)
        OR (actor_type IS NOT NULL AND actor_id IS NOT NULL
            AND actor_type IN ('operator', 'user') AND octet_length(actor_id) BETWEEN 1 AND 64))
);
CREATE INDEX audit_events_project_time ON audit_events(project_id, created_at DESC, id DESC);
CREATE INDEX audit_events_actor_time ON audit_events(actor_type, actor_id, created_at DESC);

CREATE FUNCTION nucleus_reject_audit_change() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'audit events are append-only' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER audit_events_no_change BEFORE UPDATE OR DELETE ON audit_events
FOR EACH ROW EXECUTE FUNCTION nucleus_reject_audit_change();
CREATE TRIGGER audit_events_no_truncate BEFORE TRUNCATE ON audit_events
FOR EACH STATEMENT EXECUTE FUNCTION nucleus_reject_audit_change();

CREATE TABLE starter_project (
    slot integer PRIMARY KEY CHECK (slot = 1),
    project_id uuid NOT NULL UNIQUE REFERENCES projects(id) ON DELETE CASCADE,
    state text NOT NULL CHECK (state IN ('unowned', 'adopted'))
);

-- Preserve the serialized byte bounds for application documents. In
-- particular, policy decoding must still see duplicate JSON keys.
CREATE TABLE collections (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL,
    schema_json json NOT NULL CHECK (octet_length(schema_json::text) <= 32768),
    schema_version bigint NOT NULL CHECK (schema_version > 0),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);
CREATE INDEX collections_project_created ON collections(project_id, created_at, id);

CREATE TABLE records (
    project_id uuid NOT NULL,
    collection_id uuid NOT NULL,
    id uuid NOT NULL,
    data_json json NOT NULL CHECK (octet_length(data_json::text) <= 262144),
    version bigint NOT NULL CHECK (version > 0),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, collection_id, id),
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);
CREATE INDEX records_collection_created ON records(project_id, collection_id, created_at, id);

CREATE TABLE record_references (
    project_id uuid NOT NULL,
    source_id uuid NOT NULL,
    field_name text NOT NULL,
    target_collection_id uuid NOT NULL,
    target_id uuid NOT NULL,
    PRIMARY KEY (project_id, source_id, field_name),
    FOREIGN KEY (project_id, source_id) REFERENCES records(project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, target_collection_id, target_id)
        REFERENCES records(project_id, collection_id, id)
);
CREATE INDEX record_references_target ON record_references(project_id, target_collection_id, target_id);

CREATE TABLE policies (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id text NOT NULL,
    resource_type text NOT NULL,
    resource_id text,
    action text NOT NULL,
    effect text NOT NULL CHECK (effect IN ('allow', 'deny')),
    expression_json json NOT NULL CHECK (octet_length(expression_json::text) BETWEEN 2 AND 16384),
    version bigint NOT NULL CHECK (version > 0),
    created_at timestamptz NOT NULL,
    collection_id uuid,
    insertion_order bigint GENERATED ALWAYS AS IDENTITY,
    CHECK (collection_id IS NULL OR (resource_type = 'record' AND resource_id IS NULL
        AND action IN ('record.read', 'record.write', 'record.delete'))),
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);
CREATE INDEX policies_lookup ON policies(project_id, resource_type, resource_id, action);
CREATE INDEX policies_collection_action ON policies(project_id, resource_type, action, collection_id);
CREATE INDEX policies_storage_target ON policies(project_id, resource_type, action, resource_id)
    WHERE collection_id IS NULL;

CREATE FUNCTION nucleus_seed_storage_bucket_policies() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO policies (project_id, id, resource_type, action, effect, expression_json, version, created_at)
    VALUES
        (NEW.id, gen_random_uuid()::text, 'bucket', 'bucket.create', 'allow', '{"op":"true"}', 1, NEW.created_at),
        (NEW.id, gen_random_uuid()::text, 'bucket', 'bucket.read', 'allow', '{"op":"true"}', 1, NEW.created_at);
    RETURN NEW;
END;
$$;
CREATE TRIGGER seed_storage_bucket_policies AFTER INSERT ON projects
FOR EACH ROW EXECUTE FUNCTION nucleus_seed_storage_bucket_policies();

CREATE TABLE collection_policy_versions (
    project_id uuid NOT NULL,
    collection_id uuid NOT NULL,
    action text NOT NULL CHECK (action IN ('record.read', 'record.write', 'record.delete')),
    version bigint NOT NULL CHECK (version >= 0),
    PRIMARY KEY (project_id, collection_id, action),
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);

CREATE TABLE local_storage_installation (
    slot smallint PRIMARY KEY CHECK (slot = 1),
    root_id uuid NOT NULL
);

CREATE TABLE buckets (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
    quota_bytes bigint NOT NULL CHECK (quota_bytes > 0),
    policy_version bigint NOT NULL CHECK (policy_version > 0),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);

CREATE TABLE objects (
    project_id uuid NOT NULL,
    bucket_id uuid NOT NULL,
    id uuid NOT NULL,
    object_key text NOT NULL,
    blob_id uuid NOT NULL UNIQUE,
    size bigint NOT NULL CHECK (size >= 0),
    digest bytea NOT NULL CHECK (octet_length(digest) = 32),
    content_type text NOT NULL,
    status text NOT NULL CHECK (status = 'ready'),
    version bigint NOT NULL CHECK (version > 0),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, bucket_id) REFERENCES buckets(project_id, id) ON DELETE CASCADE
);
CREATE INDEX objects_bucket_id ON objects(project_id, bucket_id, id);

CREATE TABLE uploads (
    project_id uuid NOT NULL,
    bucket_id uuid NOT NULL,
    id uuid NOT NULL,
    expected_size bigint NOT NULL CHECK (expected_size >= 0),
    expires_at timestamptz NOT NULL,
    state text NOT NULL CHECK (state IN ('reserved', 'completed', 'released', 'expired')),
    created_at timestamptz NOT NULL,
    CHECK (expires_at > created_at),
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, bucket_id) REFERENCES buckets(project_id, id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX uploads_global_id ON uploads(id);
CREATE INDEX uploads_bucket_id ON uploads(project_id, bucket_id, id);
CREATE INDEX uploads_project_active ON uploads(project_id, expires_at) WHERE state = 'reserved';
CREATE INDEX uploads_recovery ON uploads(project_id, id) WHERE state <> 'completed';

CREATE TABLE outbox_sequence (
    project_id uuid PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    last_sequence bigint NOT NULL CHECK (last_sequence > 0),
    pruned_through bigint NOT NULL DEFAULT 0 CHECK (pruned_through >= 0),
    last_event_id text NOT NULL DEFAULT ''
);

CREATE TABLE outbox (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    sequence bigint NOT NULL CHECK (sequence > 0),
    event_id uuid NOT NULL,
    event_type text NOT NULL CHECK (event_type IN ('record.created', 'record.updated', 'record.deleted')),
    collection_id uuid NOT NULL,
    resource_id uuid NOT NULL,
    record_version bigint NOT NULL CHECK (record_version > 0),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, sequence),
    UNIQUE (project_id, event_id),
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);
CREATE INDEX outbox_created_at ON outbox(created_at, project_id, sequence);

CREATE TABLE outbox_cursor_alias (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    event_id uuid NOT NULL,
    sequence bigint NOT NULL CHECK (sequence > 0),
    collection_id text NOT NULL DEFAULT '',
    resource_id text NOT NULL DEFAULT '',
    event_type text NOT NULL DEFAULT '',
    insertion_order bigint GENERATED ALWAYS AS IDENTITY,
    PRIMARY KEY (project_id, event_id)
);
CREATE INDEX outbox_cursor_alias_project_order ON outbox_cursor_alias(project_id, insertion_order DESC);
CREATE INDEX outbox_cursor_alias_sequence_order ON outbox_cursor_alias(project_id, sequence, insertion_order DESC);

CREATE TABLE record_tombstones (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    collection_id uuid NOT NULL,
    record_id uuid NOT NULL,
    record_version bigint NOT NULL CHECK (record_version > 0),
    data_json json NOT NULL,
    deleted_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, collection_id, record_id)
);
CREATE INDEX record_tombstones_retention ON record_tombstones(project_id, deleted_at);

CREATE TABLE outbox_legacy_delete_cutover (
    project_id uuid PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    sequence bigint NOT NULL CHECK (sequence > 0)
);

CREATE TABLE outbox_replay_checkpoints (
    project_id uuid PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    sequence bigint NOT NULL CHECK (sequence >= 0)
);

CREATE TABLE outbox_replay_checkpoint_context (
    singleton integer PRIMARY KEY CHECK (singleton = 1),
    source_schema_version integer NOT NULL CHECK (source_schema_version >= 0),
    recorded_at timestamptz NOT NULL,
    schema16_epoch_at timestamptz,
    repaired_at timestamptz
);
INSERT INTO outbox_replay_checkpoint_context (singleton, source_schema_version, recorded_at)
VALUES (1, 20, transaction_timestamp());
