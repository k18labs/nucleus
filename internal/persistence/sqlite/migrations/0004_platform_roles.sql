ALTER TABLE operators ADD COLUMN platform_role TEXT NOT NULL DEFAULT 'operator'
    CHECK (platform_role IN ('operator', 'auditor'));

-- Remember that bootstrap has closed even if the operator rows are removed.
CREATE TABLE bootstrap_enrollment (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    closed INTEGER NOT NULL CHECK (closed IN (0, 1))
);

INSERT INTO bootstrap_enrollment (id, closed)
VALUES (1,
    EXISTS (SELECT 1 FROM operators)
    OR EXISTS (
        SELECT 1 FROM audit_events
        WHERE project_id IS NULL AND action = 'operator.enroll' AND outcome = 'success'
    )
);

CREATE TRIGGER bootstrap_enrollment_close AFTER INSERT ON operators
BEGIN
    UPDATE bootstrap_enrollment SET closed = 1 WHERE id = 1 AND closed = 0;
END;
