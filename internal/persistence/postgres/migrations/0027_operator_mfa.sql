ALTER TABLE sessions ADD COLUMN mfa_verified_at timestamptz;

CREATE TABLE operator_mfa_factors (
    operator_id uuid PRIMARY KEY REFERENCES operators(id) ON DELETE CASCADE,
    state text NOT NULL CHECK (state IN ('pending', 'active')),
    factor_version bigint NOT NULL CHECK (factor_version > 0),
    format_version integer NOT NULL CHECK (format_version = 1),
    nonce bytea NOT NULL CHECK (octet_length(nonce) = 12),
    encrypted_seed bytea NOT NULL CHECK (octet_length(encrypted_seed) BETWEEN 16 AND 1048592),
    wrapped_key_id text NOT NULL CHECK (length(wrapped_key_id) BETWEEN 1 AND 64),
    wrapped_nonce bytea NOT NULL CHECK (octet_length(wrapped_nonce) = 12),
    wrapped_key bytea NOT NULL CHECK (octet_length(wrapped_key) = 48),
    created_at timestamptz NOT NULL,
    confirmed_at timestamptz,
    last_accepted_counter bigint NOT NULL DEFAULT -1 CHECK (last_accepted_counter >= -1),
    CHECK ((state = 'pending' AND confirmed_at IS NULL) OR (state = 'active' AND confirmed_at IS NOT NULL))
);

CREATE TABLE operator_mfa_recovery_codes (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    operator_id uuid NOT NULL REFERENCES operators(id) ON DELETE CASCADE,
    code_digest bytea NOT NULL UNIQUE CHECK (octet_length(code_digest) = 32),
    created_at timestamptz NOT NULL,
    consumed_at timestamptz
);
CREATE INDEX operator_mfa_recovery_codes_operator ON operator_mfa_recovery_codes(operator_id, consumed_at);

CREATE TABLE operator_login_challenges (
    challenge_hash bytea PRIMARY KEY CHECK (octet_length(challenge_hash) = 32),
    operator_id uuid NOT NULL REFERENCES operators(id) ON DELETE CASCADE,
    purpose text NOT NULL CHECK (purpose IN ('verify', 'enroll')),
    expires_at timestamptz NOT NULL,
    attempts smallint NOT NULL DEFAULT 0 CHECK (attempts BETWEEN 0 AND 5),
    consumed_at timestamptz,
    created_at timestamptz NOT NULL
);
CREATE INDEX operator_login_challenges_operator ON operator_login_challenges(operator_id, created_at);
CREATE INDEX operator_login_challenges_expiry ON operator_login_challenges(expires_at);
