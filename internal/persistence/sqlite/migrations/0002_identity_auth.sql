CREATE TABLE operators (
    id TEXT PRIMARY KEY NOT NULL,
    normalized_email TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL CHECK (length(password_hash) > 0),
    status TEXT NOT NULL CHECK (status IN ('active', 'disabled')),
    created_at TEXT NOT NULL
);

CREATE TABLE users (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    email_normalized TEXT NOT NULL,
    password_hash TEXT,
    verified_at TEXT,
    status TEXT NOT NULL CHECK (status IN ('pending', 'active', 'disabled')),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, email_normalized),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE identities (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    provider TEXT NOT NULL,
    subject TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, provider, subject),
    FOREIGN KEY (project_id, user_id) REFERENCES users(project_id, id) ON DELETE CASCADE
);

CREATE TABLE roles (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    name TEXT NOT NULL,
    permissions_json TEXT NOT NULL,
    version INTEGER NOT NULL CHECK (version > 0),
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE memberships (
    project_id TEXT NOT NULL,
    principal_type TEXT NOT NULL CHECK (principal_type IN ('operator', 'user')),
    principal_id TEXT NOT NULL,
    role_id TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, principal_type, principal_id, role_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, role_id) REFERENCES roles(project_id, id) ON DELETE CASCADE
);

CREATE TRIGGER memberships_principal_exists_insert
BEFORE INSERT ON memberships
WHEN (NEW.principal_type = 'operator' AND NOT EXISTS (
        SELECT 1 FROM operators WHERE id = NEW.principal_id
    )) OR (NEW.principal_type = 'user' AND NOT EXISTS (
        SELECT 1 FROM users WHERE project_id = NEW.project_id AND id = NEW.principal_id
    ))
BEGIN
    SELECT RAISE(ABORT, 'membership principal does not exist in scope');
END;

CREATE TRIGGER memberships_principal_exists_update
BEFORE UPDATE OF project_id, principal_type, principal_id ON memberships
WHEN (NEW.principal_type = 'operator' AND NOT EXISTS (
        SELECT 1 FROM operators WHERE id = NEW.principal_id
    )) OR (NEW.principal_type = 'user' AND NOT EXISTS (
        SELECT 1 FROM users WHERE project_id = NEW.project_id AND id = NEW.principal_id
    ))
BEGIN
    SELECT RAISE(ABORT, 'membership principal does not exist in scope');
END;

CREATE TRIGGER memberships_operator_cleanup
AFTER DELETE ON operators
BEGIN
    DELETE FROM memberships WHERE principal_type = 'operator' AND principal_id = OLD.id;
END;

CREATE TRIGGER memberships_user_cleanup
AFTER DELETE ON users
BEGIN
    DELETE FROM memberships WHERE principal_type = 'user' AND principal_id = OLD.id AND project_id = OLD.project_id;
END;

CREATE INDEX memberships_principal ON memberships(principal_type, principal_id, project_id);

CREATE TABLE policies (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id TEXT,
    action TEXT NOT NULL,
    effect TEXT NOT NULL CHECK (effect IN ('allow', 'deny')),
    expression_json TEXT NOT NULL CHECK (length(expression_json) BETWEEN 2 AND 16384),
    version INTEGER NOT NULL CHECK (version > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX policies_lookup ON policies(project_id, resource_type, resource_id, action);

CREATE TABLE sessions (
    id TEXT PRIMARY KEY NOT NULL,
    family_id TEXT NOT NULL,
    principal_type TEXT NOT NULL CHECK (principal_type IN ('operator', 'user')),
    principal_id TEXT NOT NULL,
    project_id TEXT,
    access_hash BLOB NOT NULL UNIQUE CHECK (length(access_hash) = 32),
    refresh_hash BLOB NOT NULL UNIQUE CHECK (length(refresh_hash) = 32),
    access_expires_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    revoked_at TEXT,
    created_at TEXT NOT NULL,
    CHECK ((principal_type = 'operator' AND project_id IS NULL) OR (principal_type = 'user' AND project_id IS NOT NULL)),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, principal_id) REFERENCES users(project_id, id) ON DELETE CASCADE
);

CREATE INDEX sessions_principal ON sessions(principal_type, principal_id, project_id);
CREATE INDEX sessions_family ON sessions(family_id);
CREATE INDEX sessions_expiry ON sessions(expires_at);

CREATE TABLE session_refresh_tokens (
    token_hash BLOB PRIMARY KEY NOT NULL CHECK (length(token_hash) = 32),
    session_id TEXT NOT NULL,
    family_id TEXT NOT NULL,
    issued_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    consumed_at TEXT,
    FOREIGN KEY (session_id) REFERENCES sessions(id) ON DELETE CASCADE
);

CREATE INDEX session_refresh_tokens_session ON session_refresh_tokens(session_id, issued_at);
CREATE INDEX session_refresh_tokens_expiry ON session_refresh_tokens(expires_at);

CREATE TABLE api_keys (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    prefix TEXT NOT NULL,
    secret_hash BLOB NOT NULL UNIQUE CHECK (length(secret_hash) = 32),
    scopes_json TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    revoked_at TEXT,
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, prefix),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX api_keys_expiry ON api_keys(project_id, expires_at);

CREATE TABLE challenges (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    purpose TEXT NOT NULL,
    token_hash BLOB NOT NULL UNIQUE CHECK (length(token_hash) = 32),
    expires_at TEXT NOT NULL,
    consumed_at TEXT,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX challenges_expiry ON challenges(project_id, purpose, expires_at);

CREATE TABLE audit_events (
    id TEXT PRIMARY KEY NOT NULL,
    project_id TEXT,
    actor_type TEXT,
    actor_id TEXT,
    action TEXT NOT NULL CHECK (length(action) BETWEEN 1 AND 64),
    target_type TEXT NOT NULL CHECK (length(target_type) BETWEEN 1 AND 32),
    target_id TEXT NOT NULL CHECK (length(target_id) BETWEEN 1 AND 64),
    outcome TEXT NOT NULL CHECK (outcome IN ('success', 'denied', 'failure')),
    request_id TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 64),
    created_at TEXT NOT NULL,
    CHECK ((actor_type IS NULL AND actor_id IS NULL) OR (actor_type IN ('operator', 'user') AND length(actor_id) BETWEEN 1 AND 64)),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE RESTRICT
);

CREATE INDEX audit_events_project_time ON audit_events(project_id, created_at DESC, id DESC);
CREATE INDEX audit_events_actor_time ON audit_events(actor_type, actor_id, created_at DESC);

CREATE TRIGGER audit_events_no_duplicate
BEFORE INSERT ON audit_events
WHEN EXISTS (SELECT 1 FROM audit_events WHERE id = NEW.id)
BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;

CREATE TRIGGER audit_events_no_update
BEFORE UPDATE ON audit_events
BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;

CREATE TRIGGER audit_events_no_delete
BEFORE DELETE ON audit_events
BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;
