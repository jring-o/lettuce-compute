-- Lossy: drops all correlation group assignments. The version 33 execution
-- snapshots remain. PostgreSQL cannot remove an enum value in place, so
-- JSON_SCHEMA remains available after rollback.
ALTER TABLE public.work_units
    DROP COLUMN IF EXISTS correlation_group;
