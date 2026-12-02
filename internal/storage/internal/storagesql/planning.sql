-- name: NextPlan :one
SELECT piece_cid, required_profile FROM piece_work WHERE plan_after <= statement_timestamp()
ORDER BY plan_after, piece_cid, required_profile LIMIT 1 FOR UPDATE SKIP LOCKED;

-- name: PieceDemand :one
SELECT clock_timestamp()::timestamptz AS checked_at,
    EXISTS (SELECT 1 FROM client_protection_demand
        WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = sqlc.arg(required_profile))::boolean AS needed;

-- name: CountCoverage :one
SELECT count(*) FILTER (WHERE established) AS established, count(*) AS covered,
    (SELECT count(DISTINCT b.provider_id) FROM storage_batch_ready b
        JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(eligible_payees)::text[])) AS cfg(id, payee)
            ON (cfg.id, cfg.payee) = (b.provider_id, b.payee)
        WHERE b.piece_cid = sqlc.arg(piece_cid)::bytea AND b.required_profile = sqlc.arg(required_profile)::text
            AND b.retained_until > sqlc.arg(min_retention)::timestamptz)::bigint AS staged
FROM storage_coverage
WHERE piece_cid = sqlc.arg(piece_cid)::bytea AND required_profile = sqlc.arg(required_profile)::text;

-- name: SetPlanAfter :exec
UPDATE piece_work SET plan_after = sqlc.arg(plan_after)
WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = sqlc.arg(required_profile);

-- name: PlanPulls :one
WITH bindings AS (
    SELECT t.id::text AS provider_id, t.base::text AS base
    FROM ROWS FROM (unnest(sqlc.arg(provider_ids)::text[]), unnest(sqlc.arg(route_bases)::text[])) AS t(id, base)
), destinations AS (
    SELECT d.provider_id, min(coalesce(d.last_selected_at, '-infinity')) AS last_selected_at
    FROM storage_datasets d
    JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(eligible_payees)::text[])) AS cfg(id, payee)
        ON (cfg.id, cfg.payee) = (d.provider_id, d.payee)
    WHERE d.new_work_after IS NOT NULL AND d.profile = sqlc.arg(required_profile)
        AND NOT EXISTS (SELECT 1 FROM storage_coverage c
            WHERE (c.piece_cid, c.required_profile, c.provider_id) = (sqlc.arg(piece_cid), d.profile, d.provider_id))
        AND NOT EXISTS (SELECT 1 FROM storage_batch_cooldowns b
            WHERE (b.piece_cid, b.required_profile, b.provider_id) = (sqlc.arg(piece_cid), d.profile, d.provider_id))
        AND NOT EXISTS (SELECT 1 FROM storage_staged_sources s WHERE s.piece_cid = sqlc.arg(piece_cid)
            AND s.provider_id = d.provider_id AND s.access_mode = 'public' AND s.unavailable_at IS NULL
            AND s.retained_until > sqlc.arg(min_retention)::timestamptz)
    GROUP BY d.provider_id
), candidates AS (
    SELECT d.provider_id, d.last_selected_at,
        s.source_id, s.source_entry_id, s.retrieval_url, s.retained_until,
        hashtextextended(d.provider_id || '/' || sqlc.arg(piece_text)::text, 0) AS tie
    FROM destinations d
    CROSS JOIN LATERAL (
        SELECT * FROM (
            SELECT s.id AS source_id, NULL::uuid AS source_entry_id, s.retained_until,
                coalesce(nullif(b.base, '') || '/' || sqlc.arg(piece_text)::text, s.retrieval_url) AS retrieval_url
            FROM storage_staged_sources s JOIN bindings b USING (provider_id)
            WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.provider_id <> d.provider_id
                AND s.unavailable_at IS NULL AND s.retained_until > sqlc.arg(min_retention)::timestamptz
                AND s.access_mode = 'public'
            UNION ALL
            SELECT NULL::uuid, p.id, NULL::timestamptz, b.base || '/' || sqlc.arg(piece_text)::text
            FROM storage_established_placements p JOIN bindings b USING (provider_id)
            WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.provider_id <> d.provider_id
                AND p.access_mode = 'public' AND b.base <> ''
        ) source
        WHERE NOT EXISTS (SELECT 1 FROM storage_transfers t
            WHERE (t.piece_cid, t.required_profile, t.provider_id) = (sqlc.arg(piece_cid), sqlc.arg(required_profile), d.provider_id)
                AND t.failed AND t.finished_at > sqlc.arg(recent_failure)::timestamptz AND t.source_url = source.retrieval_url
                AND (t.source_id = source.source_id OR t.source_entry_id = source.source_entry_id))
        ORDER BY retained_until DESC NULLS LAST, source_id, source_entry_id LIMIT 1
    ) s
), pulls AS (
    INSERT INTO storage_transfers (piece_cid, required_profile, provider_id, source_id, source_entry_id, source_url, plan_until)
    SELECT sqlc.arg(piece_cid), sqlc.arg(required_profile), p.provider_id,
        p.source_id, p.source_entry_id, p.retrieval_url, sqlc.arg(plan_until)::timestamptz
    FROM candidates p ORDER BY retained_until DESC NULLS LAST, last_selected_at, tie, provider_id
    LIMIT sqlc.arg(missing)
    RETURNING id
), queued AS (
    INSERT INTO storage_io (id, kind) SELECT id, 'pull' FROM pulls RETURNING id
)
SELECT count(*) FROM queued;

-- name: PlanRefreshes :exec
WITH refreshes AS (
    INSERT INTO storage_refreshes (source_id, retain_until)
    SELECT s.id, sqlc.arg(retain_until)::timestamptz FROM storage_staged_sources s
    WHERE s.provider_id = ANY(sqlc.arg(provider_ids)::text[])
        AND s.piece_cid = sqlc.arg(piece_cid) AND s.access_mode = 'public'
        AND s.unavailable_at IS NULL AND s.retained_until <= sqlc.arg(refresh_by)::timestamptz
        AND (s.retained_until > sqlc.arg(checked_at)::timestamptz OR sqlc.arg(recover_expired)::boolean)
        AND NOT EXISTS (SELECT 1 FROM storage_refreshes r WHERE r.source_id = s.id AND r.finished_at IS NULL)
    ORDER BY s.retained_until, s.id LIMIT sqlc.arg(refresh_limit)
    ON CONFLICT (source_id) WHERE finished_at IS NULL DO NOTHING RETURNING id
)
INSERT INTO storage_io (id, kind) SELECT id, 'refresh' FROM refreshes;
