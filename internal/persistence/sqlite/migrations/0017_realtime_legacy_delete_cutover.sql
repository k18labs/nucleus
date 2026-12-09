CREATE TABLE outbox_legacy_delete_cutover (
    project_id TEXT PRIMARY KEY,
    sequence INTEGER NOT NULL CHECK (typeof(sequence) = 'integer' AND sequence > 0),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

INSERT INTO outbox_legacy_delete_cutover(project_id, sequence)
SELECT project_id, max(sequence)
FROM outbox
WHERE event_type='record.deleted'
GROUP BY project_id;
