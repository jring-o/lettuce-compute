CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_work_units_correlation_group
    ON public.work_units (correlation_group)
    WHERE correlation_group IS NOT NULL;
