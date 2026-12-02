-- name: ReadPull :one
SELECT p.piece_cid, p.id::text AS placement_id, t.intent
FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
WHERE t.id = sqlc.arg(id)::text::uuid;

-- name: PullIssueState :one
SELECT t.issued_at, coalesce(p.state = 'waiting' AND p.plan_until > statement_timestamp() AND
    p.provider_id = ANY(sqlc.arg(eligible_providers)::text[]) AND (CASE WHEN t.source_id IS NOT NULL THEN
    s.unavailable_at IS NULL AND s.retained_until > clock_timestamp() AND s.retrieval_url = sqlc.arg(source_url)::text
    ELSE sqlc.arg(route_current)::boolean AND committed.provider_id = sqlc.arg(source_provider)::text
        AND committed.piece_cid = p.piece_cid END) AND
    EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = p.piece_cid AND i.protect), false)::boolean AS can_issue
FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
LEFT JOIN storage_staged_sources s ON s.id = t.source_id
LEFT JOIN storage_established_placements committed ON committed.id = t.source_placement_id
WHERE t.id = sqlc.arg(id)::text::uuid;

-- name: MarkPullIssued :one
UPDATE storage_transfers SET issued_at = clock_timestamp() WHERE id = sqlc.arg(id)::text::uuid
RETURNING issued_at;

-- name: PulledSource :one
SELECT s.id::text AS source_id, (s.unavailable_at IS NULL)::boolean AS available, s.retained_until,
    statement_timestamp()::timestamptz AS checked_at,
    (SELECT count(DISTINCT p.provider_id) FROM storage_established_placements p
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.provider_id = ANY(sqlc.arg(eligible_providers)::text[]))::bigint AS established
FROM storage_staged_sources s
WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.provider_id = sqlc.arg(provider_id) AND s.reference = sqlc.arg(reference);

-- name: FinishPull :exec
UPDATE storage_transfers SET finished_at = clock_timestamp(), failed = sqlc.arg(failed),
    result_source_id = NULLIF(sqlc.arg(source_id)::text, '')::uuid WHERE id = sqlc.arg(id)::text::uuid;

-- name: SetPlacementReady :execrows
UPDATE storage_placements SET state = 'ready', source_id = sqlc.arg(source_id)::text::uuid, commit_by = sqlc.arg(commit_by)
WHERE id = sqlc.arg(id)::text::uuid AND state = 'waiting' AND plan_until > statement_timestamp();

-- name: CloseWaitingPlacement :exec
UPDATE storage_placements SET state = sqlc.arg(state)::text WHERE id = sqlc.arg(id)::text::uuid AND state = 'waiting';

-- name: ReadRefresh :one
SELECT s.piece_cid, s.id::text AS source_id, s.provider_id, s.reference, r.retain_until
FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = sqlc.arg(id)::text::uuid;

-- name: RefreshIssueState :one
SELECT r.issued_at, r.provider_scope, (s.unavailable_at IS NULL AND s.retained_until < r.retain_until AND
    EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = s.piece_cid AND i.protect) AND
    (SELECT count(DISTINCT p.provider_id) FROM storage_established_placements p WHERE p.piece_cid = s.piece_cid
        AND p.provider_id = ANY(sqlc.arg(eligible_providers)::text[])) < sqlc.arg(protection_target)::bigint)::boolean AS needed
FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = sqlc.arg(id)::text::uuid;

-- name: MarkRefreshIssued :one
UPDATE storage_refreshes SET issued_at = clock_timestamp(), provider_scope = sqlc.arg(provider_scope)::text
WHERE id = sqlc.arg(id)::text::uuid RETURNING issued_at;

-- name: MarkSourceUnavailable :exec
UPDATE storage_staged_sources SET unavailable_at = sqlc.arg(issued_at)::timestamptz
WHERE id = sqlc.arg(id)::text::uuid AND observed_at <= sqlc.arg(issued_at)::timestamptz;

-- name: ExtendSourceGuarantee :exec
UPDATE storage_staged_sources SET retained_until = GREATEST(retained_until, sqlc.arg(retained_until)::timestamptz),
    observed_at = sqlc.arg(issued_at)::timestamptz
WHERE id = sqlc.arg(id)::text::uuid AND unavailable_at IS NULL AND observed_at <= sqlc.arg(issued_at)::timestamptz;

-- name: FinishRefresh :exec
UPDATE storage_refreshes SET finished_at = clock_timestamp(), failed = sqlc.arg(failed)
WHERE id = sqlc.arg(id)::text::uuid;
