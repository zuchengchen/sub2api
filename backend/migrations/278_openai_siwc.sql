CREATE TABLE IF NOT EXISTS openai_siwc_grants (
    account_id BIGINT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    owner_user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    host_id TEXT NOT NULL,
    revision BIGINT NOT NULL DEFAULT 0,
    protocol TEXT NOT NULL DEFAULT 'codex' CHECK (protocol IN ('codex', 'siwc')),
    proxy_ids JSONB NOT NULL DEFAULT '[]'::jsonb CHECK (jsonb_typeof(proxy_ids) = 'array'),
    grant_encrypted TEXT NOT NULL DEFAULT ''
);

CREATE OR REPLACE FUNCTION delete_siwc_grants_on_soft_delete()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_TABLE_NAME = 'accounts' THEN
        DELETE FROM openai_siwc_grants WHERE account_id = NEW.id;
    ELSE
        DELETE FROM openai_siwc_grants WHERE owner_user_id = NEW.id;
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS accounts_delete_openai_siwc_grants ON accounts;
CREATE TRIGGER accounts_delete_openai_siwc_grants
AFTER UPDATE OF deleted_at ON accounts
FOR EACH ROW WHEN (OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL)
EXECUTE FUNCTION delete_siwc_grants_on_soft_delete();

DROP TRIGGER IF EXISTS users_delete_openai_siwc_grants ON users;
CREATE TRIGGER users_delete_openai_siwc_grants
AFTER UPDATE OF deleted_at ON users
FOR EACH ROW WHEN (OLD.deleted_at IS NULL AND NEW.deleted_at IS NOT NULL)
EXECUTE FUNCTION delete_siwc_grants_on_soft_delete();
