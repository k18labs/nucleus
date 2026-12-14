-- Existing sessions have no recorded password proof. Require a password login
-- before using one for operator management.
ALTER TABLE sessions ADD COLUMN password_verified_at TEXT;

UPDATE bootstrap_enrollment SET closed = 1
WHERE id = 1 AND closed = 0 AND EXISTS (
    SELECT 1 FROM audit_events
    WHERE project_id IS NULL AND action = 'operator.enroll' AND outcome = 'success'
);
