-- Storage metadata is project scoped. A bucket ID alone cannot join an
-- object or reservation to a bucket in another project.
CREATE TABLE buckets (
    project_id TEXT NOT NULL,
    id TEXT NOT NULL,
    name TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 100),
    quota_bytes INTEGER NOT NULL CHECK (typeof(quota_bytes) = 'integer' AND quota_bytes > 0),
    policy_version INTEGER NOT NULL CHECK (typeof(policy_version) = 'integer' AND policy_version > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    UNIQUE (project_id, name),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE objects (
    project_id TEXT NOT NULL,
    bucket_id TEXT NOT NULL,
    id TEXT NOT NULL,
    object_key TEXT NOT NULL,
    blob_id TEXT NOT NULL UNIQUE,
    size INTEGER NOT NULL CHECK (typeof(size) = 'integer' AND size >= 0),
    digest BLOB NOT NULL CHECK (typeof(digest) = 'blob' AND length(digest) = 32),
    content_type TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status = 'ready'),
    version INTEGER NOT NULL CHECK (typeof(version) = 'integer' AND version > 0),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, bucket_id) REFERENCES buckets(project_id, id) ON DELETE CASCADE
);

CREATE INDEX objects_bucket_id ON objects(project_id, bucket_id, id);

CREATE TABLE uploads (
    project_id TEXT NOT NULL,
    bucket_id TEXT NOT NULL,
    id TEXT NOT NULL,
    expected_size INTEGER NOT NULL CHECK (typeof(expected_size) = 'integer' AND expected_size >= 0),
    expires_at TEXT NOT NULL CHECK (expires_at > created_at),
    state TEXT NOT NULL CHECK (state IN ('reserved', 'completed', 'released', 'expired')),
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, id),
    FOREIGN KEY (project_id, bucket_id) REFERENCES buckets(project_id, id) ON DELETE CASCADE
);

CREATE INDEX uploads_bucket_id ON uploads(project_id, bucket_id, id);
CREATE INDEX uploads_project_active ON uploads(project_id, expires_at) WHERE state = 'reserved';
