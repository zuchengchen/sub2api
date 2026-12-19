-- This digest tracks encrypted private SIWC records projected for binary
-- rollback. Newly authorized accounts use the native store only.
ALTER TABLE openai_siwc_credentials
    ADD COLUMN legacy_projection_digest TEXT NOT NULL DEFAULT '';
