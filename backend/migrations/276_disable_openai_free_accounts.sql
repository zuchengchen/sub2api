-- Keep Free OpenAI OAuth accounts out of scheduling across credential and
-- status writers. A paid plan change leaves explicit reactivation to the admin.
CREATE OR REPLACE FUNCTION public.enforce_openai_free_account_disabled()
RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, public
AS $$
DECLARE
    keep_inactive boolean;
BEGIN
    keep_inactive := jsonb_typeof(NEW.credentials -> 'plan_type') = 'string'
        AND regexp_replace(lower(NEW.credentials ->> 'plan_type'), '[[:space:]_-]+', '', 'g') = 'free';

    IF keep_inactive IS NOT TRUE AND TG_OP = 'UPDATE' THEN
        -- A plan change may arrive with stale status and scheduling fields.
        keep_inactive := OLD.deleted_at IS NULL
            AND OLD.platform = 'openai'
            AND OLD.type IN ('oauth', 'setup-token')
            AND OLD.status = 'inactive'
            AND OLD.schedulable = false
            AND jsonb_typeof(OLD.credentials -> 'plan_type') = 'string'
            AND regexp_replace(lower(OLD.credentials ->> 'plan_type'), '[[:space:]_-]+', '', 'g') = 'free';
    END IF;

    IF keep_inactive THEN
        NEW.status := 'inactive';
        NEW.schedulable := false;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER accounts_enforce_openai_free_account_disabled
BEFORE INSERT OR UPDATE OF credentials, status, schedulable, platform, type, deleted_at
ON accounts
FOR EACH ROW
WHEN (
    NEW.deleted_at IS NULL
    AND NEW.platform = 'openai'
    AND NEW.type IN ('oauth', 'setup-token')
    AND (NEW.status IS DISTINCT FROM 'inactive' OR NEW.schedulable IS DISTINCT FROM false)
)
EXECUTE FUNCTION public.enforce_openai_free_account_disabled();

-- Backfill existing Free accounts and notify legacy scheduler outbox readers.
-- The accounts update trigger records the same changes for the dirty scheduler.
WITH disabled_accounts AS (
    UPDATE accounts
    SET status = 'inactive', schedulable = false, updated_at = NOW()
    WHERE deleted_at IS NULL
      AND platform = 'openai'
      AND type IN ('oauth', 'setup-token')
      AND jsonb_typeof(credentials -> 'plan_type') = 'string'
      AND regexp_replace(lower(credentials ->> 'plan_type'), '[[:space:]_-]+', '', 'g') = 'free'
      AND (status IS DISTINCT FROM 'inactive' OR schedulable IS DISTINCT FROM false)
    RETURNING id
)
INSERT INTO scheduler_outbox (event_type, account_id)
SELECT 'account_changed', id
FROM disabled_accounts;
