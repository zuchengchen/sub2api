-- Backfill the local Ultra Fast default for existing OpenAI Pro 500 accounts.
-- Mark our tier separately so a plan change can remove it without losing an
-- explicitly advertised upstream tier.
WITH locked_accounts AS MATERIALIZED (
    SELECT id, extra
    FROM accounts
    WHERE deleted_at IS NULL
      AND platform = 'openai'
      AND type IN ('oauth', 'setup-token')
      AND jsonb_typeof(credentials -> 'plan_type') = 'string'
      AND regexp_replace(lower(credentials ->> 'plan_type'), '[[:space:]_-]+', '', 'g') IN ('promax', 'pro500')
      AND (
          ((extra #> '{upstream_model_metadata,models,gpt-6.2-astra,codex_tool_capabilities,service_tiers}')
              @> '[{"id":"ultrafast"}]'::jsonb) IS NOT TRUE
          OR ((extra #> '{upstream_model_metadata,models,gpt-6.2-sol,codex_tool_capabilities,service_tiers}')
              @> '[{"id":"ultrafast"}]'::jsonb) IS NOT TRUE
      )
    ORDER BY id
    FOR NO KEY UPDATE
),
snapshots AS (
    SELECT id,
           CASE WHEN jsonb_typeof(extra -> 'upstream_model_metadata') = 'object'
                THEN extra -> 'upstream_model_metadata'
                ELSE '{"source":"pro500_default"}'::jsonb END AS snapshot
    FROM locked_accounts
),
catalogs AS (
    SELECT id, snapshot,
           CASE WHEN jsonb_typeof(snapshot -> 'models') = 'object'
                THEN snapshot -> 'models' ELSE '{}'::jsonb END AS models
    FROM snapshots
),
model_patches AS (
    SELECT catalog.id,
           jsonb_object_agg(target.model_id, model.entry || jsonb_build_object(
               'codex_tool_capabilities', capabilities.fields || jsonb_build_object(
                   'service_tiers', tiers.entries ||
                   '[{"id":"ultrafast","name":"Ultrafast","description":"Lowest latency; increased subscription usage.","_sub2api_pro500_default":true}]'::jsonb
               )
           )) AS models
    FROM catalogs AS catalog
    CROSS JOIN (VALUES ('gpt-6.2-astra'), ('gpt-6.2-sol')) AS target(model_id)
    CROSS JOIN LATERAL (SELECT
        CASE WHEN jsonb_typeof(catalog.models -> target.model_id) = 'object'
             THEN catalog.models -> target.model_id
             ELSE jsonb_build_object('id', target.model_id) END AS entry
    ) AS model
    CROSS JOIN LATERAL (SELECT
        CASE WHEN jsonb_typeof(model.entry -> 'codex_tool_capabilities') = 'object'
             THEN model.entry -> 'codex_tool_capabilities' ELSE '{}'::jsonb END AS fields
    ) AS capabilities
    CROSS JOIN LATERAL (SELECT
        CASE WHEN jsonb_typeof(capabilities.fields -> 'service_tiers') = 'array'
             THEN capabilities.fields -> 'service_tiers'
             WHEN NOT (capabilities.fields ? 'service_tiers')
             THEN '[{"id":"priority","name":"Fast","description":"Priority processing for lower latency."}]'::jsonb
             ELSE '[]'::jsonb END AS entries
    ) AS tiers
    WHERE NOT (tiers.entries @> '[{"id":"ultrafast"}]'::jsonb)
    GROUP BY catalog.id
),
updated_accounts AS (
    UPDATE accounts AS account
    SET extra = jsonb_set(
            CASE WHEN jsonb_typeof(account.extra) = 'object' THEN account.extra ELSE '{}'::jsonb END,
            '{upstream_model_metadata}',
            catalog.snapshot || jsonb_build_object('models', catalog.models || patch.models)
        ),
        updated_at = NOW()
    FROM catalogs AS catalog
    JOIN model_patches AS patch ON patch.id = catalog.id
    WHERE account.id = catalog.id
    RETURNING account.id
)
-- The accounts trigger marks dirty work. The outbox also refreshes running
-- instances that consume account changes through the legacy scheduler path.
INSERT INTO scheduler_outbox (event_type, account_id)
SELECT 'account_changed', id
FROM updated_accounts;
