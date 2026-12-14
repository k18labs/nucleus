ALTER TABLE sessions ADD COLUMN mfa_verified_at TEXT;

CREATE TABLE operator_mfa_factors (
    operator_id TEXT PRIMARY KEY NOT NULL REFERENCES operators(id) ON DELETE CASCADE,
    state TEXT NOT NULL CHECK (state IN ('pending', 'active')),
    factor_version INTEGER NOT NULL CHECK (typeof(factor_version) = 'integer' AND factor_version > 0),
    format_version INTEGER NOT NULL CHECK (typeof(format_version) = 'integer' AND format_version = 1),
    nonce BLOB NOT NULL CHECK (typeof(nonce) = 'blob' AND length(nonce) = 12),
    encrypted_seed BLOB NOT NULL CHECK (typeof(encrypted_seed) = 'blob' AND length(encrypted_seed) BETWEEN 16 AND 1048592),
    wrapped_key_id TEXT NOT NULL CHECK (length(wrapped_key_id) BETWEEN 1 AND 64),
    wrapped_nonce BLOB NOT NULL CHECK (typeof(wrapped_nonce) = 'blob' AND length(wrapped_nonce) = 12),
    wrapped_key BLOB NOT NULL CHECK (typeof(wrapped_key) = 'blob' AND length(wrapped_key) = 48),
    created_at TEXT NOT NULL,
    confirmed_at TEXT,
    last_accepted_counter INTEGER NOT NULL DEFAULT -1 CHECK (typeof(last_accepted_counter) = 'integer' AND last_accepted_counter >= -1),
    CHECK ((state = 'pending' AND confirmed_at IS NULL) OR (state = 'active' AND confirmed_at IS NOT NULL))
);

CREATE TABLE operator_mfa_recovery_codes (
    id INTEGER PRIMARY KEY,
    operator_id TEXT NOT NULL REFERENCES operators(id) ON DELETE CASCADE,
    code_digest BLOB NOT NULL UNIQUE CHECK (typeof(code_digest) = 'blob' AND length(code_digest) = 32),
    created_at TEXT NOT NULL,
    consumed_at TEXT
);
CREATE INDEX operator_mfa_recovery_codes_operator ON operator_mfa_recovery_codes(operator_id, consumed_at);

CREATE TABLE operator_login_challenges (
    challenge_hash BLOB PRIMARY KEY NOT NULL CHECK (typeof(challenge_hash) = 'blob' AND length(challenge_hash) = 32),
    operator_id TEXT NOT NULL REFERENCES operators(id) ON DELETE CASCADE,
    purpose TEXT NOT NULL CHECK (purpose IN ('verify', 'enroll')),
    expires_at TEXT NOT NULL,
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (typeof(attempts) = 'integer' AND attempts BETWEEN 0 AND 5),
    consumed_at TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX operator_login_challenges_operator ON operator_login_challenges(operator_id, created_at);
CREATE INDEX operator_login_challenges_expiry ON operator_login_challenges(expires_at);
