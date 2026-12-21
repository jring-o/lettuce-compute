-- The empty campaign keeps previously grouped work together within its
-- owner's namespace. The owner always comes from the authenticated leaf.
ALTER TABLE public.work_units
    ADD COLUMN correlation_campaign varchar(128) NOT NULL DEFAULT '';

CREATE FUNCTION public.correlation_owner(uuid) RETURNS text
LANGUAGE sql STABLE STRICT AS $$
    SELECT COALESCE('user:' || creator_id::text, 'key:' || encode(creator_public_key, 'hex'))
    FROM public.leafs WHERE id = $1
$$;

-- A closed attempt without a contribution must not block related work.
-- Keep both the live identity and the subject recorded at submission.
CREATE FUNCTION public.correlation_participants(
    target uuid, owner_key text, campaign text, label text
) RETURNS TABLE (unit_id uuid, account_id uuid, host_key uuid, principal text, live boolean)
LANGUAGE sql STABLE AS $$
    WITH siblings AS (
        SELECT id FROM public.work_units
        WHERE correlation_group = label AND correlation_campaign = campaign
          AND id IS DISTINCT FROM target AND public.correlation_owner(leaf_id) = owner_key
    ), participants AS (
        SELECT h.work_unit_id, h.volunteer_id, h.host_id, NULL::text AS stamped,
               h.outcome IS NULL AS live
        FROM siblings s JOIN public.work_unit_assignment_history h ON h.work_unit_id = s.id
        WHERE h.outcome IS NULL OR h.outcome = 'COMPLETED'
        UNION ALL
        SELECT r.work_unit_id, r.volunteer_id, r.host_id, r.trust_subject, false
        FROM siblings s JOIN public.results r ON r.work_unit_id = s.id
        WHERE r.validation_status IN ('PENDING', 'AGREED')
    )
    SELECT p.work_unit_id, p.volunteer_id, COALESCE(p.host_id, p.volunteer_id),
           identity_key, p.live
    FROM participants p
    JOIN public.volunteers v ON v.id = p.volunteer_id
    CROSS JOIN LATERAL (VALUES
        (CASE WHEN v.did <> '' AND v.did_binding_status IN ('OK', 'STALE') THEN v.did
              ELSE 'vol:' || v.id::text END),
        (p.stamped)
    ) AS identities(identity_key)
    WHERE identity_key IS NOT NULL
$$;

-- Serialize the same account, principal, or host within a single scope. A
-- competing transaction skips the candidate instead of waiting for a row
-- lock on an unrelated sibling. Each SELECT in this VOLATILE function sees
-- a fresh READ COMMITTED snapshot, including a writer that committed between
-- the caller's initial selection and our acquisition of the locks.
CREATE FUNCTION public.try_reserve_correlation(
    target uuid, owner_key text, campaign text, label text,
    account uuid, subject_key text, effective_host uuid
) RETURNS boolean LANGUAGE plpgsql VOLATILE STRICT AS $$
DECLARE
    scope_key text := jsonb_build_array(owner_key, campaign, label)::text;
BEGIN
    IF NOT pg_try_advisory_xact_lock(hashtextextended(scope_key || '/account/' || account::text, 0))
       OR NOT pg_try_advisory_xact_lock(hashtextextended(scope_key || '/subject/' || subject_key, 0))
       OR NOT pg_try_advisory_xact_lock(hashtextextended(scope_key || '/host/' || effective_host::text, 0))
    THEN
        RETURN false;
    END IF;
    RETURN NOT EXISTS (
        SELECT 1 FROM public.correlation_participants(target, owner_key, campaign, label) p
        WHERE p.account_id = account OR p.principal = subject_key OR p.host_key = effective_host
    );
END;
$$;
