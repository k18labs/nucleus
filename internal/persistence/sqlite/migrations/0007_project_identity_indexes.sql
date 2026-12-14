CREATE INDEX sessions_project_id ON sessions(project_id, id)
    WHERE project_id IS NOT NULL AND principal_type = 'user';

CREATE INDEX memberships_project_role ON memberships(project_id, role_id, principal_type, principal_id);
