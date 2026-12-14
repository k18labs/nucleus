ALTER TABLE operator_login_challenges ADD COLUMN credential_fingerprint BLOB
    CHECK (credential_fingerprint IS NULL OR (typeof(credential_fingerprint) = 'blob' AND length(credential_fingerprint) = 32));
