-- Lossy: the tighter submitted-byte limit survives; the two independent
-- limits cannot be reconstructed. PostgreSQL retains the unused enum label.
-- Older heads cannot enforce schemas alongside comparisons or accept over
-- 10 MiB in their old schema mode. Require an explicit config change first.
DO $$
DECLARE
    changed integer;
BEGIN
    IF EXISTS (
        SELECT 1 FROM leafs WHERE validation_config ? 'output_schema'
        AND (validation_config->>'comparison_mode' <> 'NONE'
            OR (data_config->>'max_output_size_bytes')::bigint > 10485760)
    ) THEN
        RAISE EXCEPTION 'Cannot downgrade: incompatible output schema or submitted-byte limit';
    END IF;
    LOOP
        WITH batch AS (
            SELECT id FROM leafs WHERE validation_config->>'comparison_mode' = 'NONE'
            ORDER BY id LIMIT 250 FOR UPDATE
        )
        UPDATE leafs l SET validation_config = l.validation_config ||
            jsonb_build_object('comparison_mode','JSON_SCHEMA','max_output_bytes',
                (l.data_config->>'max_output_size_bytes')::bigint)
        FROM batch WHERE l.id = batch.id;
        GET DIAGNOSTICS changed = ROW_COUNT;
        EXIT WHEN changed = 0;
    END LOOP;
END $$;
