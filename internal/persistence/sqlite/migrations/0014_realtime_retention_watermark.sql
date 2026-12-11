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
    ''
);
