-- Lossy: dropping the snapshot discards the program identity of copies
-- already dispatched without a published version. Drain those units first.
ALTER TABLE work_units DROP COLUMN pinned_execution_config;
