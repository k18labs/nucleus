CREATE TABLE collections (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    name TEXT NOT NULL,
    schema_json TEXT NOT NULL CHECK (length(CAST(schema_json AS BLOB)) <= 32768 AND json_valid(schema_json)),
    schema_version INTEGER NOT NULL CHECK (typeof(schema_version) = 'integer' AND schema_version > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX collections_project_created ON collections(project_id, created_at, id);

CREATE TABLE records (
    project_id TEXT NOT NULL,
    collection_id TEXT NOT NULL,
    id TEXT NOT NULL,
    data_json TEXT NOT NULL CHECK (length(CAST(data_json AS BLOB)) <= 262144 AND json_valid(data_json)),
    version INTEGER NOT NULL CHECK (typeof(version) = 'integer' AND version > 0),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, collection_id, id),
    FOREIGN KEY (project_id, collection_id) REFERENCES collections(project_id, id) ON DELETE CASCADE
);

CREATE INDEX records_collection_created ON records(project_id, collection_id, created_at, id);

CREATE TABLE record_references (
    project_id TEXT NOT NULL,
    source_id TEXT NOT NULL,
    field_name TEXT NOT NULL,
    target_collection_id TEXT NOT NULL,
    target_id TEXT NOT NULL,
    PRIMARY KEY (project_id, source_id, field_name),
    FOREIGN KEY (project_id, source_id) REFERENCES records(project_id, id) ON DELETE CASCADE,
    FOREIGN KEY (project_id, target_collection_id, target_id) REFERENCES records(project_id, collection_id, id)
);

CREATE INDEX record_references_target ON record_references(project_id, target_collection_id, target_id);
