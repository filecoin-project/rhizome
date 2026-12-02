-- name: NextPlan :one
SELECT piece_cid FROM storage_pieces WHERE plan_after <= statement_timestamp()
ORDER BY plan_after, piece_cid LIMIT 1 FOR UPDATE SKIP LOCKED;

-- name: PieceDemand :one
SELECT clock_timestamp()::timestamptz AS checked_at,
    EXISTS(SELECT 1 FROM storage_interests WHERE piece_cid = $1 AND protect) AS needed;

-- name: CancelInapplicablePlacements :exec
UPDATE storage_placements AS p SET state = 'canceled'
WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.state IN ('waiting', 'ready') AND (
    NOT sqlc.arg(needed)::boolean OR p.plan_until <= sqlc.arg(checked_at)::timestamptz
    OR NOT (p.provider_id = ANY(sqlc.arg(eligible_providers)::text[])) OR
    EXISTS (SELECT 1 FROM storage_established_placements x WHERE x.piece_cid = p.piece_cid AND x.provider_id = p.provider_id) OR
    p.state = 'ready' AND NOT EXISTS (SELECT 1 FROM storage_staged_sources s WHERE s.id = p.source_id
        AND s.unavailable_at IS NULL AND s.retained_until > sqlc.arg(checked_at)::timestamptz));

-- name: CountCoverage :one
SELECT count(*) FILTER (WHERE established) AS established, count(*) FILTER (WHERE NOT established) AS planned FROM (
    SELECT provider_id, bool_or(established) AS established FROM (
        SELECT s.provider_id, true AS established FROM storage_established_placements s WHERE s.piece_cid = sqlc.arg(piece_cid)
        UNION ALL
        SELECT p.provider_id, false FROM storage_planned_placements p WHERE p.piece_cid = sqlc.arg(piece_cid)
    ) attempts WHERE provider_id = ANY(sqlc.arg(eligible_providers)::text[]) GROUP BY provider_id
) protection;

-- name: CancelPiecePlacements :exec
UPDATE storage_placements SET state = 'canceled'
WHERE piece_cid = $1 AND state IN ('waiting', 'ready');

-- name: TightenCommitDeadline :exec
UPDATE storage_placements p
SET commit_by = LEAST(p.commit_by, sqlc.arg(deadline)::timestamptz, s.retained_until - sqlc.arg(retention_margin_ms)::bigint * interval '1 millisecond')
FROM storage_staged_sources s WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.state = 'ready' AND p.source_id = s.id
AND p.commit_by > LEAST(sqlc.arg(deadline)::timestamptz, s.retained_until - sqlc.arg(retention_margin_ms)::bigint * interval '1 millisecond');

-- name: SetPlanAfter :exec
UPDATE storage_pieces SET plan_after = sqlc.narg(plan_after) WHERE piece_cid = sqlc.arg(piece_cid);

-- name: PlanSources :many
SELECT destination.id::text AS destination, source.id::text AS source_id, source.provider_id, source.retrieval_url, source.retained_until
FROM unnest(sqlc.arg(eligible_providers)::text[]) AS destination(id)
LEFT JOIN storage_dataset_slots slot ON slot.provider_id = destination.id
LEFT JOIN storage_datasets d ON d.id = slot.current_id
LEFT JOIN storage_backend_operations creation ON creation.id = d.id
CROSS JOIN LATERAL (
    SELECT s.id, s.provider_id, s.retrieval_url, s.retained_until FROM (
        SELECT staged.id, staged.provider_id, staged.retrieval_url, staged.retained_until FROM storage_staged_sources staged
        WHERE staged.piece_cid = sqlc.arg(piece_cid) AND staged.unavailable_at IS NULL AND staged.retained_until > sqlc.arg(min_retention)::timestamptz
        UNION ALL
        SELECT p.id, p.provider_id, ((sqlc.arg(route_bases)::text[])[route.ordinal::integer] || '/' || sqlc.arg(piece_text)::text)::text, NULL::timestamptz
        FROM storage_established_placements p
        JOIN unnest(sqlc.arg(route_providers)::text[]) WITH ORDINALITY AS route(id, ordinal) ON route.id = p.provider_id
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.provider_id <> destination.id
    ) AS s
    WHERE s.provider_id = destination.id OR NOT EXISTS (
        SELECT 1 FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
        WHERE (t.source_id = s.id OR t.source_placement_id = s.id) AND p.provider_id = destination.id
            AND t.failed AND t.finished_at > sqlc.arg(recent_failure)::timestamptz
            AND t.intent ->> 'SourceURL' = s.retrieval_url)
    ORDER BY (s.provider_id = destination.id) DESC, s.retained_until DESC NULLS LAST, s.id LIMIT 1
) AS source
WHERE coalesce(slot.retry_after <= sqlc.arg(checked_at)::timestamptz, true)
AND (creation.id IS NULL OR d.ready_for_additions OR creation.plan_until > sqlc.arg(checked_at)::timestamptz)
AND NOT EXISTS (SELECT 1 FROM storage_established_placements p WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.provider_id = destination.id)
AND NOT EXISTS (SELECT 1 FROM storage_planned_placements p WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.provider_id = destination.id)
AND NOT EXISTS (SELECT 1 FROM storage_placements p WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.provider_id = destination.id
    AND p.plan_until > sqlc.arg(checked_at)::timestamptz AND p.state IN ('waiting', 'ready'))
AND NOT EXISTS (SELECT 1 FROM storage_batch_entries e
    JOIN storage_backend_operations op ON op.id = e.batch_id
    WHERE e.piece_cid = sqlc.arg(piece_cid) AND op.provider_id = destination.id AND op.effect_tx_hash IS NULL
    AND (op.retry_after > sqlc.arg(checked_at)::timestamptz OR op.abandoned_at IS NULL AND op.plan_until + sqlc.arg(backend_cooldown_ms)::bigint * interval '1 millisecond' > sqlc.arg(checked_at)::timestamptz))
ORDER BY (source.provider_id = destination.id) DESC, source.retained_until DESC NULLS LAST, destination.id LIMIT sqlc.arg(missing);

-- name: PlanReadyPlacement :exec
INSERT INTO storage_placements (piece_cid, provider_id, state, source_id, commit_by, plan_until)
VALUES (sqlc.arg(piece_cid), sqlc.arg(provider_id), 'ready', sqlc.arg(source_id)::text::uuid, sqlc.arg(commit_by), sqlc.arg(plan_until));

-- name: PlanWaitingPlacement :one
INSERT INTO storage_placements (piece_cid, provider_id, state, plan_until) VALUES ($1, $2, 'waiting', $3)
RETURNING id::text;

-- name: PlanPull :exec
INSERT INTO storage_transfers (id, placement_id, source_id, source_placement_id, intent)
VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(placement_id)::text::uuid,
    NULLIF(sqlc.arg(source_id)::text, '')::uuid, NULLIF(sqlc.arg(source_placement_id)::text, '')::uuid, sqlc.arg(intent)::jsonb);

-- name: PlanRefreshes :exec
WITH refreshes AS (
    INSERT INTO storage_refreshes (source_id, retain_until)
    SELECT s.id, sqlc.arg(retain_until)::timestamptz FROM storage_staged_sources s WHERE s.piece_cid = sqlc.arg(piece_cid) AND
        s.unavailable_at IS NULL AND s.retained_until <= sqlc.arg(refresh_by)::timestamptz AND
        (s.retained_until > sqlc.arg(checked_at)::timestamptz OR (
            sqlc.arg(recover_expired)::boolean AND s.provider_id = ANY(sqlc.arg(configured_providers)::text[]))) AND
        NOT EXISTS (SELECT 1 FROM storage_refreshes r WHERE r.source_id = s.id AND r.finished_at IS NULL)
    ORDER BY s.retained_until, s.id LIMIT sqlc.arg(refresh_limit) RETURNING id
)
INSERT INTO storage_io (id, kind) SELECT id, 'refresh' FROM refreshes;
