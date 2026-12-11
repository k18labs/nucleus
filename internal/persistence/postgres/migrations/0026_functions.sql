CREATE TABLE functions (
    project_id uuid NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id uuid NOT NULL,
    name text NOT NULL CHECK (length(name) BETWEEN 1 AND 64 AND octet_length(name) = length(name)),
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);

CREATE TABLE function_revisions (
    project_id uuid NOT NULL,
    function_id uuid NOT NULL,
    id uuid NOT NULL,
    version bigint NOT NULL CHECK (version >= 1),
    artifact bytea NOT NULL CHECK (octet_length(artifact) BETWEEN 8 AND 716800),
    artifact_digest bytea NOT NULL CHECK (octet_length(artifact_digest) = 32),
    manifest_json jsonb NOT NULL,
    created_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, function_id, id),
    UNIQUE (project_id, function_id, version),
    FOREIGN KEY (project_id, function_id) REFERENCES functions(project_id, id) ON DELETE CASCADE
);

CREATE TABLE function_activations (
    project_id uuid NOT NULL,
    function_id uuid NOT NULL,
    revision_id uuid NOT NULL,
    updated_at timestamptz NOT NULL,
    PRIMARY KEY (project_id, function_id),
    FOREIGN KEY (project_id, function_id) REFERENCES functions(project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, function_id, revision_id) REFERENCES function_revisions(project_id, function_id, id) ON DELETE CASCADE
);

CREATE TABLE function_usage (
    project_id uuid PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    function_count integer NOT NULL CHECK (function_count BETWEEN 0 AND 50),
    artifact_bytes bigint NOT NULL CHECK (artifact_bytes BETWEEN 0 AND 16777216)
);

CREATE FUNCTION reject_function_revision_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'function revisions are immutable';
END;
$$;
CREATE TRIGGER function_revisions_immutable BEFORE UPDATE ON function_revisions
    FOR EACH ROW EXECUTE FUNCTION reject_function_revision_update();

UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","function.manage","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]'::jsonb
WHERE name='owner' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]'::jsonb;
UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.read","function.manage","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]'::jsonb
WHERE name='administrator' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]'::jsonb;
