-- Change only the key. Preserve the exact files pinned to each historical
-- version, assignment and audit. Run in a maintenance window on large heads.
CREATE OR REPLACE FUNCTION pg_temp.rename_shared_files(cfg jsonb) RETURNS jsonb
LANGUAGE plpgsql AS $$
BEGIN
    IF cfg ? 'model_artifacts' AND cfg->'shared_artifacts' IS DISTINCT FROM cfg->'model_artifacts' THEN
        RAISE EXCEPTION 'Conflicting shared file definitions in execution snapshot';
    END IF;
    RETURN (cfg - 'shared_artifacts') || jsonb_build_object('model_artifacts', cfg->'shared_artifacts');
END
$$;

UPDATE leafs SET execution_config = pg_temp.rename_shared_files(execution_config)
 WHERE execution_config ? 'shared_artifacts';
UPDATE leaf_artifact_versions SET execution_config = pg_temp.rename_shared_files(execution_config)
 WHERE execution_config ? 'shared_artifacts';
UPDATE work_units SET pinned_execution_config = pg_temp.rename_shared_files(pinned_execution_config)
 WHERE pinned_execution_config ? 'shared_artifacts';
UPDATE result_audits SET execution_snapshot = pg_temp.rename_shared_files(execution_snapshot)
 WHERE execution_snapshot ? 'shared_artifacts';
DROP FUNCTION pg_temp.rename_shared_files(jsonb);
