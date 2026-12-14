ALTER TABLE operator_login_challenges ADD COLUMN credential_fingerprint bytea
    CHECK (credential_fingerprint IS NULL OR octet_length(credential_fingerprint) = 32);
