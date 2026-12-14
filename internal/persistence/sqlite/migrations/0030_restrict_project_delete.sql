-- Project deletion remains unsupported until its audited asynchronous
-- lifecycle, retention policy, and external-resource cleanup are complete.
CREATE TRIGGER projects_delete_requires_lifecycle
BEFORE DELETE ON projects
BEGIN
    SELECT RAISE(ABORT, 'project deletion requires the supported lifecycle');
END;
