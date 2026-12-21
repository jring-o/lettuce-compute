-- Lossy: removes campaign labels. Rolling back code also restores the older
-- unscoped dispatch checks, which cannot enforce cross-replica separation.
DROP FUNCTION public.try_reserve_correlation(uuid, text, text, text, uuid, text, uuid);
DROP FUNCTION public.correlation_participants(uuid, text, text, text);
DROP FUNCTION public.correlation_owner(uuid);
ALTER TABLE public.work_units DROP COLUMN correlation_campaign;
