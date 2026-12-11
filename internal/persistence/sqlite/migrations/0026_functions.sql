CREATE TABLE functions (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64 AND length(CAST(name AS BLOB)) = length(name)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name)
);

CREATE TABLE function_revisions (
    project_id TEXT NOT NULL,
    function_id TEXT NOT NULL,
    id TEXT NOT NULL,
    version INTEGER NOT NULL CHECK (typeof(version) = 'integer' AND version >= 1),
    artifact BLOB NOT NULL CHECK (typeof(artifact) = 'blob' AND length(artifact) BETWEEN 8 AND 716800),
    artifact_digest BLOB NOT NULL CHECK (typeof(artifact_digest) = 'blob' AND length(artifact_digest) = 32),
    manifest_json TEXT NOT NULL CHECK (json_valid(manifest_json) AND length(CAST(manifest_json AS BLOB)) BETWEEN 2 AND 8192),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, function_id, id),
    UNIQUE (project_id, function_id, version),
    FOREIGN KEY (project_id, function_id) REFERENCES functions(project_id, id) ON DELETE CASCADE
);

CREATE TABLE function_activations (
    project_id TEXT NOT NULL,
    function_id TEXT NOT NULL,
    revision_id TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (project_id, function_id),
    FOREIGN KEY (project_id, function_id) REFERENCES functions(project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, function_id, revision_id) REFERENCES function_revisions(project_id, function_id, id) ON DELETE CASCADE
);

CREATE TABLE function_usage (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    function_count INTEGER NOT NULL CHECK (typeof(function_count) = 'integer' AND function_count BETWEEN 0 AND 50),
    artifact_bytes INTEGER NOT NULL CHECK (typeof(artifact_bytes) = 'integer' AND artifact_bytes BETWEEN 0 AND 16777216)
);

CREATE TRIGGER function_revisions_immutable
BEFORE UPDATE ON function_revisions
BEGIN
    SELECT RAISE(ABORT, 'function revisions are immutable');
END;

UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","function.manage","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]'
WHERE name='owner' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]';
UPDATE roles SET permissions_json='["audit.read","bucket.create","bucket.read","collection.read","function.manage","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]'
WHERE name='administrator' AND permissions_json='["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]';
