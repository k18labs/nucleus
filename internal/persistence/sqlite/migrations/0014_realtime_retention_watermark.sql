ALTER TABLE outbox_sequence
    ADD COLUMN pruned_through INTEGER NOT NULL DEFAULT 0
    CHECK (typeof(pruned_through) = 'integer' AND pruned_through >= 0);

ALTER TABLE outbox_sequence
    ADD COLUMN last_event_id TEXT NOT NULL DEFAULT '';

UPDATE outbox_sequence
SET last_event_id = coalesce(
    (SELECT event_id FROM outbox
     WHERE outbox.project_id = outbox_sequence.project_id
     ORDER BY sequence DESC LIMIT 1),
    '00000000-0000-4000-8000-000000000000'
), pruned_through = max(pruned_through, coalesce(
    (SELECT min(sequence) - 1 FROM outbox WHERE outbox.project_id = outbox_sequence.project_id),
    last_sequence
));

CREATE TABLE outbox_cursor_alias (
    project_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    sequence INTEGER NOT NULL CHECK (typeof(sequence) = 'integer' AND sequence > 0),
    PRIMARY KEY (project_id, event_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

INSERT INTO outbox_cursor_alias(project_id, event_id, sequence)
SELECT project_id, last_event_id, last_sequence FROM outbox_sequence;
