ALTER TABLE audit_events ADD COLUMN service_name TEXT
    CHECK (service_name IS NULL OR (
        project_id IS NOT NULL AND actor_type IS NULL AND actor_id IS NULL
        AND length(service_name) BETWEEN 1 AND 64 AND service_name NOT GLOB '*[^a-z0-9-]*' AND length(CAST(service_name AS BLOB)) = length(service_name)
    ));
