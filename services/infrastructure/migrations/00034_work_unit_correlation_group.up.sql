-- An early development version of migration 33 created correlation groups
-- before the execution snapshot was introduced. Upgrade both shapes in place.
ALTER TABLE public.work_units
    ADD COLUMN IF NOT EXISTS pinned_execution_config jsonb;

-- Related work units share a group so that a verification copy can be
-- assigned to a volunteer and machine independent of the original copy.
ALTER TABLE public.work_units
    ADD COLUMN IF NOT EXISTS correlation_group character varying(128)
    CONSTRAINT chk_work_units_correlation_group
    CHECK (char_length(correlation_group) BETWEEN 1 AND 128);

ALTER TYPE public.comparison_mode ADD VALUE IF NOT EXISTS 'JSON_SCHEMA';
