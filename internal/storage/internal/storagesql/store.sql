-- name: VerifyBinding :one
SELECT chain_id, fwss, verifier, filecoin_pay, payer
FROM storage_backend_binding WHERE singleton;

-- name: EnsureProtectionWork :exec
INSERT INTO piece_work (piece_cid, required_profile, plan_after)
SELECT DISTINCT cid, sqlc.arg(required_profile)::text, statement_timestamp()
FROM unnest(sqlc.arg(piece_cids)::bytea[]) AS t(cid)
ORDER BY cid ON CONFLICT DO NOTHING;

-- name: LockProtectionWork :exec
SELECT piece_cid FROM piece_work
WHERE piece_cid = ANY(sqlc.arg(piece_cids)::bytea[]) AND required_profile = sqlc.arg(required_profile)
ORDER BY piece_cid FOR UPDATE;

-- name: WakeProtectionWork :exec
UPDATE piece_work SET plan_after = LEAST(plan_after, statement_timestamp())
WHERE piece_cid = ANY(sqlc.arg(piece_cids)::bytea[]) AND required_profile = sqlc.arg(required_profile);

-- name: LockSourceProtection :many
SELECT required_profile FROM piece_work WHERE piece_cid = sqlc.arg(piece_cid)
ORDER BY required_profile FOR UPDATE;

-- name: WakeSourceProtection :exec
UPDATE piece_work SET plan_after = LEAST(plan_after, statement_timestamp())
WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = ANY(sqlc.arg(required_profiles)::text[]);

-- name: NextSourceWake :one
SELECT due.id, due.piece_cid, due.staged FROM (
    (SELECT s.id::text AS id, s.piece_cid, true AS staged FROM storage_staged_sources s
    WHERE s.wake_due ORDER BY s.id LIMIT 1)
    UNION ALL
    (SELECT e.placement_id::text AS id, e.piece_cid, false AS staged FROM storage_batch_entries e
    WHERE e.source_wake_due ORDER BY e.placement_id LIMIT 1)
) AS due ORDER BY due.id LIMIT 1;

-- name: LockStagedSourceWake :exec
SELECT s.id FROM storage_staged_sources s WHERE s.id = sqlc.arg(id)::text::uuid FOR UPDATE;

-- name: LockCommittedSourceWake :exec
SELECT e.placement_id FROM storage_batch_entries e
WHERE e.placement_id = sqlc.arg(id)::text::uuid FOR UPDATE;

-- name: SourceWakeKeysLocked :one
SELECT NOT EXISTS (SELECT 1 FROM piece_work WHERE piece_cid = sqlc.arg(piece_cid)
    AND required_profile <> ALL(coalesce(sqlc.arg(required_profiles)::text[], '{}'::text[])))::boolean AS all_locked;

-- name: ConsumeStagedSourceWake :execrows
UPDATE storage_staged_sources SET wake_due = false WHERE id = sqlc.arg(id)::text::uuid AND wake_due;

-- name: ConsumeCommittedSourceWake :execrows
UPDATE storage_batch_entries SET source_wake_due = false
WHERE placement_id = sqlc.arg(id)::text::uuid AND source_wake_due;

-- name: SaveSource :exec
INSERT INTO storage_staged_sources AS s
    (piece_cid, provider_id, provider_scope, reference, access_mode, access_scope, retrieval_url, observed_at, retained_until)
VALUES (sqlc.arg(piece_cid), sqlc.arg(provider_id), sqlc.arg(provider_scope), sqlc.arg(reference), sqlc.arg(access_mode),
    sqlc.arg(access_scope), sqlc.arg(retrieval_url), sqlc.arg(observed_at), sqlc.arg(retained_until))
ON CONFLICT (piece_cid, provider_id, provider_scope, reference, access_mode, access_scope) DO UPDATE
SET retrieval_url = CASE WHEN s.observed_at = EXCLUDED.observed_at THEN s.retrieval_url ELSE EXCLUDED.retrieval_url END,
    observed_at = EXCLUDED.observed_at,
    retained_until = CASE WHEN s.unavailable_at IS NULL THEN GREATEST(s.retained_until, EXCLUDED.retained_until) ELSE EXCLUDED.retained_until END,
    unavailable_at = NULL, wake_due = true
WHERE (s.observed_at < EXCLUDED.observed_at AND (s.unavailable_at IS NULL OR s.unavailable_at < EXCLUDED.observed_at))
   OR (s.observed_at = EXCLUDED.observed_at AND s.unavailable_at IS NULL AND s.retained_until < EXCLUDED.retained_until);

-- name: LockExactSource :one
SELECT (unavailable_at IS NULL AND retrieval_url = sqlc.arg(retrieval_url)
    AND retained_until >= sqlc.arg(min_retention) AND retained_until > clock_timestamp())::boolean AS usable
FROM storage_staged_sources WHERE piece_cid = sqlc.arg(piece_cid) AND provider_id = sqlc.arg(provider_id)
    AND provider_scope = sqlc.arg(provider_scope) AND reference = sqlc.arg(reference)
    AND access_mode = sqlc.arg(access_mode) AND access_scope = sqlc.arg(access_scope)
FOR SHARE;

-- name: WitnessRoutes :many
WITH bindings AS (
    SELECT t.id::text AS provider_id, t.scope::text AS provider_scope, t.base::text AS base
    FROM ROWS FROM (unnest(sqlc.arg(provider_ids)::text[]), unnest(sqlc.arg(provider_scopes)::text[]),
        unnest(sqlc.arg(route_bases)::text[])) AS t(id, scope, base)
), candidates AS (
    SELECT s.retrieval_url, 0 AS priority, s.retained_until, s.observed_at
    FROM storage_staged_sources s JOIN bindings b USING (provider_id, provider_scope)
    WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.unavailable_at IS NULL AND s.retained_until > statement_timestamp()
        AND s.access_mode = 'public' AND s.access_scope = ''
    UNION ALL
    SELECT (b.base || '/' || sqlc.arg(piece_text)::text)::text, 1, NULL::timestamptz, NULL::timestamptz
    FROM storage_established_placements p JOIN bindings b USING (provider_id, provider_scope)
    WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.access_mode = 'public' AND p.access_scope = '' AND b.base <> ''
), distinct_routes AS (
    SELECT DISTINCT ON (retrieval_url) retrieval_url, priority, retained_until, observed_at FROM candidates
    ORDER BY retrieval_url, priority, retained_until DESC NULLS LAST, observed_at DESC NULLS LAST
)
SELECT retrieval_url FROM distinct_routes
ORDER BY priority, retained_until DESC NULLS LAST, observed_at DESC NULLS LAST, retrieval_url LIMIT sqlc.arg(route_limit);

-- name: ProviderCoverage :many
WITH coverage AS (
    SELECT s.registry_id, s.provider_id, true AS established FROM storage_established_placements s
    WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.required_profile = sqlc.arg(required_profile)
    UNION ALL
    SELECT p.registry_id, p.provider_id, false FROM storage_planned_placements p
    WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)
), providers AS (
    SELECT DISTINCT ON (registry_id) provider_id, established FROM coverage
    ORDER BY registry_id, established DESC, provider_id
)
SELECT provider_id, established FROM providers ORDER BY provider_id;
