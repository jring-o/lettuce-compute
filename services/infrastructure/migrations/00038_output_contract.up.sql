-- Output schemas constrain inline JSON independently of the comparison
-- method. Retain the old enum value for upgrades; new requests use NONE
-- to opt into one eligible result without cross-copy comparison.
ALTER TYPE public.comparison_mode ADD VALUE IF NOT EXISTS 'NONE';

-- Only development heads have stored JSON_SCHEMA leaves. Keep the tighter
-- of the two previous limits, including the old 10 MiB schema default.
DO $$
DECLARE
    changed integer;
BEGIN
    LOOP
        WITH batch AS (
            SELECT id FROM leafs
            WHERE validation_config->>'comparison_mode' = 'JSON_SCHEMA'
            ORDER BY id LIMIT 250 FOR UPDATE
        )
        UPDATE leafs l SET
            validation_config = (l.validation_config - 'max_output_bytes') ||
                '{"comparison_mode":"NONE"}'::jsonb,
            data_config = jsonb_set(l.data_config, '{max_output_size_bytes}', to_jsonb(LEAST(
                NULLIF((l.data_config->>'max_output_size_bytes')::bigint, 0),
                NULLIF((l.validation_config->>'max_output_bytes')::bigint, 0),
                10485760::bigint
            )))
        FROM batch WHERE l.id = batch.id;
        GET DIAGNOSTICS changed = ROW_COUNT;
        EXIT WHEN changed = 0;
    END LOOP;
END $$;
