-- Upgrade only the previous built-in Pelican models. Blank settings follow the
-- OAuth default, and custom models and historical test snapshots stay intact.
UPDATE test_settings
SET config = jsonb_set(config, '{model}', '"gpt-6.3-astra"'::jsonb),
    updated_at = NOW()
WHERE test_type = 'pelican'
  AND btrim(config->>'model') IN ('gpt-6-astra', 'gpt-6.2-astra');

-- Allow more time for xhigh without replacing a custom timeout.
UPDATE test_settings
SET config = jsonb_set(config, '{timeout_seconds}', '600'::jsonb),
    updated_at = NOW()
WHERE test_type = 'pelican'
  AND config->'timeout_seconds' = '300'::jsonb;
