-- Keep standalone API key cooldowns across service restarts.
ALTER TABLE api_keys
    ADD COLUMN IF NOT EXISTS cyber_policy_unban_at TIMESTAMPTZ,
    ADD CONSTRAINT api_keys_cyber_policy_disabled_check
        CHECK (cyber_policy_unban_at IS NULL OR status IN ('disabled', 'inactive'));

CREATE INDEX IF NOT EXISTS idx_api_keys_cyber_policy_unban_at
    ON api_keys (cyber_policy_unban_at, id)
    WHERE deleted_at IS NULL AND cyber_policy_unban_at IS NOT NULL;
