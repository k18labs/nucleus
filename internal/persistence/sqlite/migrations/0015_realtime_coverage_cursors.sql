CREATE TABLE outbox_cursor_alias (
    project_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    sequence INTEGER NOT NULL CHECK (typeof(sequence) = 'integer' AND sequence > 0),
    PRIMARY KEY (project_id, event_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

-- Conservatively require a snapshot if any historical sequence is absent.
-- This covers pre-0014 pruning and non-prefix deletes, including a missing head.
UPDATE outbox_sequence
SET pruned_through = max(pruned_through,
    CASE WHEN (SELECT count(*) FROM outbox WHERE project_id=outbox_sequence.project_id) < last_sequence
         THEN last_sequence ELSE 0 END),
    last_event_id = coalesce((SELECT event_id FROM outbox
        WHERE project_id=outbox_sequence.project_id AND sequence=outbox_sequence.last_sequence), '');
