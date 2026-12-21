-- Preserve the execution config of units first dispatched before their
-- leaf had a published version. NULL in both pin columns means undispatched.
-- Older heads did not retain historical configs, so do not guess at a backfill.
ALTER TABLE work_units ADD COLUMN pinned_execution_config jsonb;
