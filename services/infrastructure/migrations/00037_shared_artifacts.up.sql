-- Change only the key. Preserve the exact files pinned to each historical
-- version, assignment and audit. Run in a maintenance window on large heads.
CREATE OR REPLACE FUNCTION pg_temp.rename_shared_files(cfg jsonb) RETURNS jsonb
LANGUAGE plpgsql AS $$
BEGIN
    IF cfg ? 'shared_artifacts' AND cfg->'model_artifacts' IS DISTINCT FROM cfg->'shared_artifacts' THEN
        RAISE EXCEPTION 'Conflicting shared file definitions in execution snapshot';
    END IF;
    RETURN (cfg - 'model_artifacts') || jsonb_build_object('shared_artifacts', cfg->'model_artifacts');
END
$$;

UPDATE leafs SET execution_config = pg_temp.rename_shared_files(execution_config)
 WHERE execution_config ? 'model_artifacts';
UPDATE leaf_artifact_versions SET execution_config = pg_temp.rename_shared_files(execution_config)
 WHERE execution_config ? 'model_artifacts';
UPDATE work_units SET pinned_execution_config = pg_temp.rename_shared_files(pinned_execution_config)
 WHERE pinned_execution_config ? 'model_artifacts';
UPDATE result_audits SET execution_snapshot = pg_temp.rename_shared_files(execution_snapshot)
 WHERE execution_snapshot ? 'model_artifacts';
DROP FUNCTION pg_temp.rename_shared_files(jsonb);
