-- Only previously created or adopted console projects receive the default.
-- Explicit metadata policies and every record policy keep their prior meaning.
INSERT INTO policies (project_id,id,resource_type,action,effect,expression_json,version,created_at)
SELECT p.id, 'console-collection-read', 'collection', 'collection.read', 'allow', '{"op":"true"}', 1, p.created_at
FROM projects p
WHERE p.id IN (SELECT a.target_id FROM audit_events a WHERE a.project_id IS NULL AND a.actor_type='operator'
  AND a.action IN ('project.create','project.adopt') AND a.target_type='project'
  AND a.outcome='success')
AND NOT EXISTS (SELECT 1 FROM policies existing WHERE existing.project_id=p.id AND
  (existing.id='console-collection-read' OR (existing.resource_type='collection' AND existing.action='collection.read')));
