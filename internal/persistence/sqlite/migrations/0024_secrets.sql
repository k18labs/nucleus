CREATE TABLE secrets (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 128 AND length(CAST(name AS BLOB)) = length(name)),
    active_version INTEGER NOT NULL CHECK (typeof(active_version) = 'integer' AND active_version >= 1),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name),
    UNIQUE (project_id, id, active_version)
);

CREATE TABLE secret_versions (
    project_id TEXT NOT NULL,
    secret_id TEXT NOT NULL,
    version INTEGER NOT NULL CHECK (typeof(version) = 'integer' AND version >= 1),
    format_version INTEGER NOT NULL CHECK (format_version = 1),
    nonce BLOB NOT NULL CHECK (typeof(nonce) = 'blob' AND length(nonce) = 12),
    ciphertext BLOB NOT NULL CHECK (typeof(ciphertext) = 'blob' AND length(ciphertext) BETWEEN 16 AND 1048592),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, secret_id, version),
    FOREIGN KEY (project_id, secret_id) REFERENCES secrets(project_id, id) ON DELETE CASCADE
);

CREATE TABLE secret_key_wrappings (
    project_id TEXT NOT NULL,
    secret_id TEXT NOT NULL,
    version INTEGER NOT NULL CHECK (typeof(version) = 'integer' AND version >= 1),
    key_id TEXT NOT NULL CHECK (length(key_id) BETWEEN 1 AND 64 AND key_id NOT GLOB '*[^A-Za-z0-9_-]*'),
    nonce BLOB NOT NULL CHECK (typeof(nonce) = 'blob' AND length(nonce) = 12),
    wrapped_key BLOB NOT NULL CHECK (typeof(wrapped_key) = 'blob' AND length(wrapped_key) = 48),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, secret_id, version, key_id),
    FOREIGN KEY (project_id, secret_id, version) REFERENCES secret_versions(project_id, secret_id, version) ON DELETE CASCADE
);

CREATE INDEX secrets_project_name ON secrets(project_id, name);
CREATE INDEX secret_versions_project_created ON secret_versions(project_id, created_at, secret_id, version);

CREATE TRIGGER secret_versions_immutable_update
BEFORE UPDATE ON secret_versions
BEGIN
    SELECT RAISE(ABORT, 'secret versions are immutable');
END;

CREATE TRIGGER secret_key_wrappings_immutable_update
BEFORE UPDATE ON secret_key_wrappings
BEGIN
    SELECT RAISE(ABORT, 'secret key wrappings are immutable');
END;

-- Upgrade only the exact v0.8 built-in permission bundles. Unknown or
-- customized role JSON is preserved and gains no new authority.
UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]'
WHERE name='owner' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","user.manage"]';
UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]'
WHERE name='administrator' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","user.manage"]';
