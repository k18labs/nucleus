CREATE TABLE outbox_cursor_alias (
    project_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    sequence INTEGER NOT NULL CHECK (typeof(sequence) = 'integer' AND sequence > 0),
    collection_id TEXT NOT NULL DEFAULT '',
    resource_id TEXT NOT NULL DEFAULT '',
    event_type TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (project_id, event_id),
    FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
);

-- Preserve synthetic schema-14 watermarks before correcting a missing head.
INSERT OR IGNORE INTO outbox_cursor_alias(project_id, event_id, sequence, collection_id, resource_id, event_type)
SELECT sequence.project_id, sequence.last_event_id, sequence.last_sequence,
       coalesce(head.collection_id, ''), coalesce(head.resource_id, ''), coalesce(head.event_type, '')
FROM outbox_sequence AS sequence
LEFT JOIN outbox AS head ON head.project_id=sequence.project_id AND head.sequence=sequence.last_sequence
WHERE sequence.last_event_id <> ''
  AND NOT EXISTS (SELECT 1 FROM outbox WHERE outbox.project_id=sequence.project_id AND outbox.event_id=sequence.last_event_id);

-- Record the highest missing sequence. Rows above it form the contiguous
-- retained suffix; cursors in that suffix can still replay without a snapshot.
WITH gaps AS (
    SELECT sequence.project_id, max(
        coalesce((SELECT max(event.sequence-1) FROM outbox AS event
            WHERE event.project_id=sequence.project_id AND event.sequence>1
              AND NOT EXISTS(SELECT 1 FROM outbox AS previous WHERE previous.project_id=event.project_id AND previous.sequence=event.sequence-1)), 0),
        CASE WHEN EXISTS(SELECT 1 FROM outbox WHERE project_id=sequence.project_id AND sequence=sequence.last_sequence) THEN 0 ELSE sequence.last_sequence END
    ) AS missing_through
    FROM outbox_sequence AS sequence
    GROUP BY sequence.project_id
)
UPDATE outbox_sequence
SET pruned_through = max(pruned_through, coalesce((SELECT missing_through FROM gaps WHERE gaps.project_id=outbox_sequence.project_id), 0)),
    last_event_id = CASE
        WHEN EXISTS (SELECT 1 FROM outbox_cursor_alias WHERE project_id=outbox_sequence.project_id AND event_id=outbox_sequence.last_event_id AND sequence=outbox_sequence.last_sequence)
            THEN last_event_id
        ELSE coalesce((SELECT event_id FROM outbox WHERE project_id=outbox_sequence.project_id AND sequence=outbox_sequence.last_sequence), '')
    END;
