CREATE TABLE starter_project (
    slot INTEGER PRIMARY KEY CHECK (slot = 1),
    project_id TEXT NOT NULL UNIQUE REFERENCES projects(id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN ('unowned', 'adopted'))
);

-- Earlier versions of init reserved this slug and name without a marker.
INSERT INTO starter_project (slot, project_id, state)
SELECT 1, p.id, CASE WHEN EXISTS (SELECT 1 FROM memberships WHERE project_id = p.id)
    THEN 'adopted' ELSE 'unowned' END
FROM projects AS p
WHERE p.slug = 'starter' AND p.name = 'Starter Project';

-- Discovery accepts typed principal IDs. This index lets it detect the rare
-- case of a project-local user ID that appears in more than one project.
CREATE INDEX users_id_project ON users(id, project_id);
