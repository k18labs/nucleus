-- Project deletion remains unsupported until its audited asynchronous
-- lifecycle, retention policy, and external-resource cleanup are complete.
CREATE FUNCTION nucleus_reject_project_delete() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'project deletion requires the supported lifecycle' USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER projects_delete_requires_lifecycle
BEFORE DELETE ON projects
FOR EACH ROW EXECUTE FUNCTION nucleus_reject_project_delete();
