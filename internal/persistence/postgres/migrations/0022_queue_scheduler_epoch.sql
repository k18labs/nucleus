CREATE TABLE queue_scheduler_epoch (
    slot INTEGER PRIMARY KEY CHECK (slot = 1),
    startup_cutoff timestamptz
);
INSERT INTO queue_scheduler_epoch(slot) VALUES (1);
