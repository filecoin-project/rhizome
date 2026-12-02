-- name: VerifyBinding :one
SELECT chain_id, fwss, verifier, filecoin_pay, payer
FROM storage_backend_binding WHERE singleton;

-- name: EnsurePieces :exec
INSERT INTO storage_pieces (piece_cid)
SELECT DISTINCT cid FROM unnest(sqlc.arg(piece_cids)::bytea[]) AS t(cid)
ORDER BY cid ON CONFLICT DO NOTHING;

-- name: LockPieces :exec
SELECT piece_cid FROM storage_pieces WHERE piece_cid = ANY(sqlc.arg(piece_cids)::bytea[])
ORDER BY piece_cid FOR UPDATE;

-- name: WakePiece :exec
UPDATE storage_pieces SET plan_after = LEAST(plan_after, statement_timestamp()) WHERE piece_cid = $1;

-- name: ReadInterest :one
SELECT piece_cid, protect FROM storage_interests
WHERE admission_id = sqlc.arg(admission_id)::text::uuid AND entry_index = sqlc.arg(entry_index)::bigint::integer;

-- name: AddInterest :exec
INSERT INTO storage_interests (admission_id, entry_index, piece_cid, protect)
VALUES (sqlc.arg(admission_id)::text::uuid, sqlc.arg(entry_index)::bigint::integer, sqlc.arg(piece_cid), true);

-- name: UpdateInterest :exec
UPDATE storage_interests SET protect = sqlc.arg(protect)
WHERE admission_id = sqlc.arg(admission_id)::text::uuid AND entry_index = sqlc.arg(entry_index)::bigint::integer;

-- name: SaveSource :execrows
INSERT INTO storage_staged_sources AS s (piece_cid, provider_id, reference, retrieval_url, observed_at, retained_until)
VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (piece_cid, provider_id, reference) DO UPDATE
SET retrieval_url = CASE WHEN s.observed_at = EXCLUDED.observed_at THEN s.retrieval_url ELSE EXCLUDED.retrieval_url END,
    observed_at = EXCLUDED.observed_at,
    retained_until = CASE WHEN s.unavailable_at IS NULL THEN GREATEST(s.retained_until, EXCLUDED.retained_until) ELSE EXCLUDED.retained_until END,
    unavailable_at = NULL
WHERE (s.observed_at < EXCLUDED.observed_at AND (s.unavailable_at IS NULL OR s.unavailable_at < EXCLUDED.observed_at))
   OR (s.observed_at = EXCLUDED.observed_at AND s.unavailable_at IS NULL AND s.retained_until < EXCLUDED.retained_until);

-- name: WitnessRoutes :many
WITH candidates AS (
    SELECT s.retrieval_url, 0 AS priority, s.retained_until, s.observed_at FROM storage_staged_sources s
    WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.unavailable_at IS NULL AND s.retained_until > statement_timestamp()
    UNION ALL
    SELECT ((sqlc.arg(route_bases)::text[])[route.ordinal::integer] || '/' || sqlc.arg(piece_text)::text)::text, 1, NULL::timestamptz, NULL::timestamptz
    FROM storage_established_placements p
    JOIN unnest(sqlc.arg(route_providers)::text[]) WITH ORDINALITY AS route(id, ordinal) ON route.id = p.provider_id
    WHERE p.piece_cid = sqlc.arg(piece_cid)
), distinct_routes AS (
    SELECT DISTINCT ON (retrieval_url) retrieval_url, priority, retained_until, observed_at FROM candidates
    ORDER BY retrieval_url, priority, retained_until DESC NULLS LAST, observed_at DESC NULLS LAST
)
SELECT retrieval_url FROM distinct_routes
ORDER BY priority, retained_until DESC NULLS LAST, observed_at DESC NULLS LAST, retrieval_url LIMIT sqlc.arg(route_limit);

-- name: ProviderCoverage :many
SELECT provider_id, bool_or(established)::boolean AS established FROM (
    SELECT s.provider_id, true AS established FROM storage_established_placements s WHERE s.piece_cid = sqlc.arg(piece_cid)
    UNION ALL
    SELECT p.provider_id, false FROM storage_planned_placements p WHERE p.piece_cid = sqlc.arg(piece_cid)
) AS coverage WHERE provider_id = ANY(sqlc.arg(eligible_providers)::text[]) GROUP BY provider_id;
