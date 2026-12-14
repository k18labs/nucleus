-- A reservation's ID also owns its private blob name.
CREATE UNIQUE INDEX uploads_global_id ON uploads(id);
CREATE INDEX uploads_recovery ON uploads(project_id,id) WHERE state <> 'completed';
