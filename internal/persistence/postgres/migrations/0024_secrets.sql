CREATE TABLE secrets (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 128 AND octet_length(name) = length(name)),
    active_version bigint NOT NULL CHECK (active_version >= 1),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name),
    UNIQUE (project_id, id, active_version)
);

CREATE TABLE secret_versions (
    project_id uuid NOT NULL,
    secret_id uuid NOT NULL,
    version bigint NOT NULL CHECK (version >= 1),
    format_version smallint NOT NULL CHECK (format_version = 1),
    nonce bytea NOT NULL CHECK (octet_length(nonce) = 12),
    ciphertext bytea NOT NULL CHECK (octet_length(ciphertext) BETWEEN 16 AND 1048592),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, secret_id, version),
    FOREIGN KEY (project_id, secret_id) REFERENCES secrets(project_id, id) ON DELETE CASCADE
);

CREATE TABLE secret_key_wrappings (
    project_id uuid NOT NULL,
    secret_id uuid NOT NULL,
    version bigint NOT NULL CHECK (version >= 1),
    key_id text NOT NULL CHECK (length(key_id) BETWEEN 1 AND 64 AND key_id ~ '^[A-Za-z0-9_-]+$'),
    nonce bytea NOT NULL CHECK (octet_length(nonce) = 12),
    wrapped_key bytea NOT NULL CHECK (octet_length(wrapped_key) = 48),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, secret_id, version, key_id),
    FOREIGN KEY (project_id, secret_id, version) REFERENCES secret_versions(project_id, secret_id, version) ON DELETE CASCADE
);

CREATE INDEX secrets_project_name ON secrets(project_id, name);
CREATE INDEX secret_versions_project_created ON secret_versions(project_id, created_at, secret_id, version);

CREATE FUNCTION reject_immutable_secret_version_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'secret versions are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER secret_versions_immutable_update
BEFORE UPDATE ON secret_versions
FOR EACH ROW EXECUTE FUNCTION reject_immutable_secret_version_update();

CREATE FUNCTION reject_immutable_secret_wrapping_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'secret key wrappings are immutable' USING ERRCODE = '55000';
END;
$$;
CREATE TRIGGER secret_key_wrappings_immutable_update
BEFORE UPDATE ON secret_key_wrappings
FOR EACH ROW EXECUTE FUNCTION reject_immutable_secret_wrapping_update();

-- Upgrade only the exact v0.8 built-in permission bundles. Unknown or
-- customized role JSON is preserved and gains no new authority.
UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]'::jsonb
WHERE name='owner' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","user.manage"]'::jsonb;
UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]'::jsonb
WHERE name='administrator' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","user.manage"]'::jsonb;
