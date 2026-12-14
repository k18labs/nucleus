-- Upgrade only recognized built-in permission sets, preserving custom roles and IDs.
WITH builtin(name, old_permissions, new_permissions) AS (VALUES
    ('owner','["audit.read","collection.create","collection.read","membership.manage","policy.manage","record.delete","record.read","record.write","user.manage"]','["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","user.manage"]'),
    ('administrator','["audit.read","collection.read","membership.manage","policy.manage","user.manage"]','["audit.read","bucket.create","bucket.read","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","user.manage"]'),
    ('developer','["collection.read"]','["bucket.read","collection.read"]'),
    ('application user','["record.delete","record.read","record.write"]','["object.create","object.delete","object.read","record.delete","record.read","record.write"]')
)
UPDATE roles AS r SET permissions_json=b.new_permissions, version=r.version+1
FROM builtin AS b
WHERE r.name=b.name
  AND length(CAST(r.permissions_json AS BLOB))<=16384
  AND CASE WHEN json_valid(r.permissions_json) THEN json_type(r.permissions_json)='array' ELSE 0 END
  AND CASE WHEN json_valid(r.permissions_json) THEN json_array_length(r.permissions_json)<=1024 ELSE 0 END
  AND (SELECT json_group_array(value) FROM
       (SELECT DISTINCT value FROM json_each(CASE WHEN json_valid(r.permissions_json) THEN r.permissions_json ELSE '[]' END)
        ORDER BY value))=b.old_permissions;

-- The new object actions apply to the concrete bucket recorded in resource_id.
CREATE INDEX policies_storage_target ON policies(project_id,resource_type,action,resource_id)
WHERE collection_id IS NULL;

INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at)
SELECT p.id,lower(hex(randomblob(16))),'bucket',a.action,'allow','{"op":"true"}',1,p.created_at
FROM projects p CROSS JOIN (SELECT 'bucket.create' AS action UNION ALL SELECT 'bucket.read') a
WHERE NOT EXISTS (SELECT 1 FROM policies WHERE project_id=p.id AND resource_type='bucket' AND action=a.action
                  AND coalesce(resource_id,'')='');

CREATE TRIGGER seed_storage_bucket_policies AFTER INSERT ON projects BEGIN
    INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at)
    VALUES (NEW.id,lower(hex(randomblob(16))),'bucket','bucket.create','allow','{"op":"true"}',1,NEW.created_at),
           (NEW.id,lower(hex(randomblob(16))),'bucket','bucket.read','allow','{"op":"true"}',1,NEW.created_at);
END;
