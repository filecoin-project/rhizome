-- name: SaveBackendBinding :exec
INSERT INTO storage_backend_binding (chain_id, payer)
SELECT n.chain_id, sqlc.arg(payer)::text FROM chain_networks n
WHERE n.chain_id = sqlc.arg(chain_id)::bigint AND n.fwss = sqlc.arg(fwss)::text
    AND n.verifier = sqlc.arg(verifier)::text AND n.filecoin_pay = sqlc.arg(filecoin_pay)::text
ON CONFLICT DO NOTHING;

-- name: VerifyBinding :one
SELECT n.chain_id, n.fwss, n.verifier, n.filecoin_pay, pin.payer
FROM storage_backend_binding pin JOIN chain_networks n USING (chain_id)
WHERE pin.singleton;

-- name: ScheduleProtectionWork :exec
INSERT INTO piece_work (piece_cid, required_profile, plan_after)
SELECT DISTINCT cid, sqlc.arg(required_profile)::text, statement_timestamp()
FROM unnest(sqlc.arg(piece_cids)::bytea[]) AS t(cid)
ORDER BY cid ON CONFLICT (piece_cid, required_profile) DO UPDATE
SET plan_after = LEAST(piece_work.plan_after, EXCLUDED.plan_after);

-- name: LockProtectionWork :exec
SELECT piece_cid FROM piece_work
WHERE piece_cid = ANY(sqlc.arg(piece_cids)::bytea[]) AND required_profile = sqlc.arg(required_profile)
ORDER BY piece_cid FOR UPDATE;

-- name: WakeProtectionWork :exec
UPDATE piece_work SET plan_after = LEAST(plan_after, statement_timestamp())
WHERE piece_cid = ANY(sqlc.arg(piece_cids)::bytea[]) AND required_profile = sqlc.arg(required_profile);

-- name: LockSourceProtection :exec
SELECT required_profile FROM piece_work WHERE piece_cid = sqlc.arg(piece_cid)
ORDER BY required_profile FOR UPDATE;

-- name: SaveSource :exec
INSERT INTO storage_staged_sources AS s
    (piece_cid, provider_id, reference, access_mode, access_scope, retrieval_url, observed_at, retained_until)
VALUES (sqlc.arg(piece_cid), sqlc.arg(provider_id), sqlc.arg(reference), sqlc.arg(access_mode),
    sqlc.arg(access_scope), sqlc.arg(retrieval_url), sqlc.arg(observed_at), sqlc.arg(retained_until))
ON CONFLICT (piece_cid, provider_id, reference, access_mode, access_scope) DO UPDATE
SET retrieval_url = CASE WHEN s.observed_at = EXCLUDED.observed_at THEN s.retrieval_url ELSE EXCLUDED.retrieval_url END,
    observed_at = EXCLUDED.observed_at,
    retained_until = CASE WHEN s.unavailable_at IS NULL THEN GREATEST(s.retained_until, EXCLUDED.retained_until) ELSE EXCLUDED.retained_until END,
    unavailable_at = NULL
WHERE (s.observed_at < EXCLUDED.observed_at AND (s.unavailable_at IS NULL OR s.unavailable_at < EXCLUDED.observed_at))
   OR (s.observed_at = EXCLUDED.observed_at AND s.unavailable_at IS NULL AND s.retained_until < EXCLUDED.retained_until);

-- name: LockExactSource :one
SELECT (unavailable_at IS NULL AND retrieval_url = sqlc.arg(retrieval_url)
    AND retained_until >= sqlc.arg(min_retention) AND retained_until > clock_timestamp())::boolean AS usable
FROM storage_staged_sources WHERE piece_cid = sqlc.arg(piece_cid) AND provider_id = sqlc.arg(provider_id)
    AND reference = sqlc.arg(reference)
    AND access_mode = sqlc.arg(access_mode) AND access_scope = sqlc.arg(access_scope)
FOR SHARE;

-- name: WitnessRoutes :many
WITH bindings AS (
    SELECT t.id::text AS provider_id, t.base::text AS base
    FROM ROWS FROM (unnest(sqlc.arg(provider_ids)::text[]), unnest(sqlc.arg(route_bases)::text[])) AS t(id, base)
), candidates AS (
    SELECT coalesce(nullif(b.base, '') || '/' || sqlc.arg(piece_text)::text, s.retrieval_url)::text AS retrieval_url,
        0 AS priority, s.retained_until, s.observed_at
    FROM storage_staged_sources s JOIN bindings b USING (provider_id)
    WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.unavailable_at IS NULL AND s.retained_until > statement_timestamp()
        AND s.access_mode = 'public' AND s.access_scope = ''
    UNION ALL
    SELECT (b.base || '/' || sqlc.arg(piece_text)::text)::text, 1, NULL::timestamptz, NULL::timestamptz
    FROM storage_established_placements p JOIN bindings b USING (provider_id)
    WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.access_mode = 'public' AND p.access_scope = '' AND b.base <> ''
), distinct_routes AS (
    SELECT DISTINCT ON (retrieval_url) retrieval_url, priority, retained_until, observed_at FROM candidates
    ORDER BY retrieval_url, priority, retained_until DESC NULLS LAST, observed_at DESC NULLS LAST
)
SELECT retrieval_url FROM distinct_routes
ORDER BY priority, retained_until DESC NULLS LAST, observed_at DESC NULLS LAST, retrieval_url LIMIT sqlc.arg(route_limit);

-- name: ProviderCoverage :many
SELECT provider_id, established FROM storage_coverage
WHERE piece_cid = sqlc.arg(piece_cid) AND required_profile = sqlc.arg(required_profile)
ORDER BY provider_id;
