-- name: NextPlan :one
SELECT piece_cid, required_profile FROM piece_work WHERE plan_after <= statement_timestamp()
ORDER BY plan_after, piece_cid, required_profile LIMIT 1 FOR UPDATE SKIP LOCKED;

-- name: PieceDemand :one
SELECT clock_timestamp()::timestamptz AS checked_at,
    EXISTS (SELECT 1 FROM client_protection_demand
        WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = sqlc.arg(required_profile))::boolean AS needed;

-- name: CancelInapplicablePlacements :exec
UPDATE storage_placements AS p SET state = 'canceled'
WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
AND p.state IN ('waiting', 'ready') AND (
    NOT sqlc.arg(needed)::boolean OR p.plan_until <= sqlc.arg(checked_at)::timestamptz
    OR NOT EXISTS (SELECT 1 FROM storage_eligible_destinations d
        JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(eligible_scopes)::text[])) AS b(id, scope)
            ON (d.provider_id, d.provider_scope) = (b.id, b.scope)
        WHERE (d.provider_id, d.provider_scope, d.registry_id, d.profile) =
            (p.provider_id, p.provider_scope, p.registry_id, p.required_profile))
    OR EXISTS (SELECT 1 FROM storage_established_placements x
        WHERE x.piece_cid = p.piece_cid AND x.required_profile = p.required_profile AND x.registry_id = p.registry_id)
    OR p.state = 'ready' AND NOT EXISTS (SELECT 1 FROM storage_staged_sources s WHERE s.id = p.source_id
        AND s.provider_id = p.provider_id AND s.provider_scope = p.provider_scope
        AND s.access_mode = 'public' AND s.access_scope = ''
        AND s.unavailable_at IS NULL AND s.retained_until > sqlc.arg(checked_at)::timestamptz));

-- name: CountCoverage :one
WITH coverage AS (
    SELECT registry_id, bool_or(established) AS established FROM (
        SELECT s.registry_id, true AS established FROM storage_established_placements s
        WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.required_profile = sqlc.arg(required_profile)
        UNION ALL
        SELECT p.registry_id, false FROM storage_planned_placements p
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
    ) attempts GROUP BY registry_id
)
SELECT count(*) FILTER (WHERE established) AS established, count(*) FILTER (WHERE NOT established) AS planned,
    (SELECT count(DISTINCT d.registry_id) FROM storage_eligible_destinations d
        JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(eligible_scopes)::text[])) AS b(id, scope)
            ON (d.provider_id, d.provider_scope) = (b.id, b.scope)
        WHERE d.profile = sqlc.arg(required_profile)
            AND NOT EXISTS (SELECT 1 FROM coverage c WHERE c.registry_id = d.registry_id))::bigint AS candidates
FROM coverage;

-- name: CancelPiecePlacements :exec
UPDATE storage_placements SET state = 'canceled'
WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = sqlc.arg(required_profile) AND state IN ('waiting', 'ready');

-- name: TightenCommitDeadline :exec
UPDATE storage_placements p
SET commit_by = LEAST(p.commit_by, sqlc.arg(deadline)::timestamptz, s.retained_until - sqlc.arg(retention_margin_ms)::bigint * interval '1 millisecond')
FROM storage_staged_sources s WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
AND p.state = 'ready' AND p.source_id = s.id
AND p.commit_by > LEAST(sqlc.arg(deadline)::timestamptz, s.retained_until - sqlc.arg(retention_margin_ms)::bigint * interval '1 millisecond');

-- name: SetPlanAfter :exec
UPDATE piece_work SET plan_after = sqlc.narg(plan_after)
WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = sqlc.arg(required_profile);

-- name: PlanSources :many
WITH bindings AS (
    SELECT t.id::text AS provider_id, t.scope::text AS provider_scope, t.base::text AS base
    FROM ROWS FROM (unnest(sqlc.arg(provider_ids)::text[]), unnest(sqlc.arg(provider_scopes)::text[]),
        unnest(sqlc.arg(route_bases)::text[])) AS t(id, scope, base)
), destinations AS (
    SELECT DISTINCT ON (d.registry_id, d.provider_id, d.provider_scope)
        d.registry_id, d.provider_id, d.provider_scope, d.last_selected_at
    FROM storage_eligible_destinations d
    JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(eligible_scopes)::text[])) AS b(id, scope)
        ON (d.provider_id, d.provider_scope) = (b.id, b.scope)
    WHERE d.profile = sqlc.arg(required_profile)
    ORDER BY d.registry_id, d.provider_id, d.provider_scope, d.last_selected_at NULLS FIRST
), candidates AS (
    SELECT DISTINCT ON (destination.registry_id)
        destination.provider_id AS destination, destination.provider_scope AS destination_scope, destination.registry_id,
        source.id::text AS source_id, source.provider_id, source.provider_scope, source.access_mode, source.access_scope,
        source.retrieval_url, source.retained_until, source.source_local,
        destination.last_selected_at,
        hashtextextended(destination.provider_id || '/' || sqlc.arg(piece_text)::text, 0) AS tie
    FROM destinations destination
    CROSS JOIN LATERAL (
        SELECT s.* FROM (
            SELECT staged.id, staged.provider_id, staged.provider_scope, staged.access_mode, staged.access_scope,
                staged.retrieval_url, staged.retained_until,
                (staged.provider_id, staged.provider_scope) = (destination.provider_id, destination.provider_scope) AS source_local
            FROM storage_staged_sources staged JOIN bindings b USING (provider_id, provider_scope)
            WHERE staged.piece_cid = sqlc.arg(piece_cid) AND staged.unavailable_at IS NULL
                AND staged.retained_until > sqlc.arg(min_retention)::timestamptz
                AND staged.access_mode = 'public' AND staged.access_scope = ''
            UNION ALL
            SELECT p.id, p.provider_id, p.provider_scope, p.access_mode, p.access_scope,
                (b.base || '/' || sqlc.arg(piece_text)::text)::text, NULL::timestamptz, false
            FROM storage_established_placements p JOIN bindings b USING (provider_id, provider_scope)
            WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.registry_id <> destination.registry_id
                AND p.access_mode = 'public' AND p.access_scope = '' AND b.base <> ''
        ) AS s
        WHERE s.source_local OR NOT EXISTS (
            SELECT 1 FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
            WHERE (t.source_id = s.id OR t.source_placement_id = s.id)
                AND (p.provider_id, p.provider_scope, p.registry_id) =
                    (destination.provider_id, destination.provider_scope, destination.registry_id)
                AND p.required_profile = sqlc.arg(required_profile)
                AND t.failed AND t.finished_at > sqlc.arg(recent_failure)::timestamptz
                AND t.intent ->> 'SourceURL' = s.retrieval_url)
        ORDER BY s.source_local DESC, s.retained_until DESC NULLS LAST, s.id LIMIT 1
    ) AS source
    WHERE NOT EXISTS (SELECT 1 FROM storage_established_placements p
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
            AND p.registry_id = destination.registry_id)
    AND NOT EXISTS (SELECT 1 FROM storage_planned_placements p
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
            AND p.registry_id = destination.registry_id)
    AND NOT EXISTS (SELECT 1 FROM storage_placements p
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
            AND p.registry_id = destination.registry_id
            AND p.plan_until > sqlc.arg(checked_at)::timestamptz AND p.state IN ('waiting', 'ready'))
    AND NOT EXISTS (SELECT 1 FROM storage_batch_entries e
        JOIN storage_placements p ON p.id = e.placement_id
        JOIN storage_batches batch ON batch.id = e.batch_id
        JOIN storage_datasets d ON d.id = batch.dataset_id
        WHERE e.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
            AND p.registry_id = destination.registry_id
            AND batch.effect_tx_hash IS NULL
            AND (batch.issued_at IS NOT NULL OR batch.frozen_at > d.new_work_after)
            AND (batch.retry_after > sqlc.arg(checked_at)::timestamptz OR batch.abandoned_at IS NULL AND
                batch.plan_until + sqlc.arg(backend_cooldown_ms)::bigint * interval '1 millisecond' > sqlc.arg(checked_at)::timestamptz))
    ORDER BY destination.registry_id, source_local DESC, source.retained_until DESC NULLS LAST,
        destination.last_selected_at NULLS FIRST, tie, destination.provider_id, destination.provider_scope
)
SELECT destination, destination_scope, registry_id, source_id, provider_id, provider_scope, access_mode, access_scope,
    retrieval_url, retained_until
FROM candidates
ORDER BY source_local DESC, retained_until DESC NULLS LAST, last_selected_at NULLS FIRST, tie, destination, registry_id
LIMIT sqlc.arg(missing);

-- name: PlanReadyPlacement :exec
INSERT INTO storage_placements (piece_cid, required_profile, provider_id, provider_scope, registry_id, state, source_id, commit_by, plan_until)
VALUES (sqlc.arg(piece_cid), sqlc.arg(required_profile), sqlc.arg(provider_id), sqlc.arg(provider_scope), sqlc.arg(registry_id)::numeric,
    'ready', sqlc.arg(source_id)::text::uuid, sqlc.arg(commit_by), sqlc.arg(plan_until));

-- name: PlanWaitingPlacement :one
INSERT INTO storage_placements (piece_cid, required_profile, provider_id, provider_scope, registry_id, state, plan_until)
VALUES (sqlc.arg(piece_cid), sqlc.arg(required_profile), sqlc.arg(provider_id), sqlc.arg(provider_scope), sqlc.arg(registry_id)::numeric,
    'waiting', sqlc.arg(plan_until))
RETURNING id::text;

-- name: PlanPull :exec
INSERT INTO storage_transfers (id, placement_id, source_id, source_placement_id, intent)
VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(placement_id)::text::uuid,
    NULLIF(sqlc.arg(source_id)::text, '')::uuid, NULLIF(sqlc.arg(source_placement_id)::text, '')::uuid, sqlc.arg(intent)::jsonb);

-- name: PlanRefreshes :exec
WITH refreshes AS (
    INSERT INTO storage_refreshes (source_id, retain_until)
    SELECT s.id, sqlc.arg(retain_until)::timestamptz FROM storage_staged_sources s
    JOIN ROWS FROM (unnest(sqlc.arg(provider_ids)::text[]), unnest(sqlc.arg(provider_scopes)::text[])) AS b(id, scope)
        ON (s.provider_id, s.provider_scope) = (b.id, b.scope)
    WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.access_mode = 'public' AND s.access_scope = ''
        AND s.unavailable_at IS NULL AND s.retained_until <= sqlc.arg(refresh_by)::timestamptz
        AND (s.retained_until > sqlc.arg(checked_at)::timestamptz OR sqlc.arg(recover_expired)::boolean)
        AND NOT EXISTS (SELECT 1 FROM storage_refreshes r WHERE r.source_id = s.id AND r.finished_at IS NULL)
    ORDER BY s.retained_until, s.id LIMIT sqlc.arg(refresh_limit)
    ON CONFLICT (source_id) WHERE finished_at IS NULL DO NOTHING RETURNING id
)
INSERT INTO storage_io (id, kind) SELECT id, 'refresh' FROM refreshes;
