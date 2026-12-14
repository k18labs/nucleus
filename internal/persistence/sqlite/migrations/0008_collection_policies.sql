CREATE TABLE policies_new (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    resource_type TEXT NOT NULL,
    resource_id TEXT,
    action TEXT NOT NULL,
    effect TEXT NOT NULL CHECK (effect IN ('allow', 'deny')),
    expression_json TEXT NOT NULL CHECK (length(expression_json) BETWEEN 2 AND 16384),
    version INTEGER NOT NULL CHECK (version > 0),
    created_at TEXT NOT NULL,
    collection_id TEXT,
    CHECK (collection_id IS NULL OR (collection_id <> '' AND resource_type = 'record' AND resource_id IS NULL
        AND action IN ('record.read', 'record.write', 'record.delete'))),
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);

INSERT INTO policies_new (project_id, id, resource_type, resource_id, action, effect, expression_json, version, created_at)
SELECT project_id, id, resource_type, resource_id, action, effect, expression_json, version, created_at FROM policies;

DROP TABLE policies;
ALTER TABLE policies_new RENAME TO policies;
CREATE INDEX policies_lookup ON policies(project_id, resource_type, resource_id, action);
CREATE INDEX policies_collection_action ON policies(project_id, resource_type, action, collection_id);

-- An empty rule set still has a version after a successful replacement.
CREATE TABLE collection_policy_versions (
    project_id TEXT NOT NULL,
    collection_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (action IN ('record.read', 'record.write', 'record.delete')),
    version INTEGER NOT NULL CHECK (typeof(version) = 'integer' AND version >= 0),
    PRIMARY KEY (project_id, collection_id, action),
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);
