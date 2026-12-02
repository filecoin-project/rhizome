-- name: ReadPull :one
SELECT p.piece_cid, p.required_profile, p.id::text AS placement_id, t.intent
FROM storage_transfers t JOIN storage_placements p ON p.id = t.placement_id
WHERE t.id = sqlc.arg(id)::text::uuid;

-- name: LockPullDatasets :many
SELECT d.id::text AS id FROM storage_transfers t
JOIN storage_placements p ON p.id = t.placement_id
LEFT JOIN storage_batch_entries e ON e.placement_id = t.source_placement_id
LEFT JOIN storage_batches b ON b.id = e.batch_id
JOIN storage_datasets d ON d.id = b.dataset_id OR (
    (d.provider_id, d.provider_scope, d.registry_id, d.profile) = (p.provider_id, p.provider_scope, p.registry_id, p.required_profile)
        AND d.new_work_after IS NOT NULL)
WHERE t.id = sqlc.arg(id)::text::uuid AND t.issued_at IS NULL
ORDER BY d.id FOR SHARE OF d;

-- name: LockPullStagedSource :exec
SELECT s.id FROM storage_transfers t JOIN storage_staged_sources s ON s.id = t.source_id
WHERE t.id = sqlc.arg(id)::text::uuid AND t.issued_at IS NULL FOR SHARE OF s;

-- name: PullIssueState :one
SELECT t.issued_at, coalesce(p.state = 'waiting' AND p.plan_until > statement_timestamp() AND
    (p.provider_id, p.provider_scope) = (sqlc.arg(destination_provider)::text, sqlc.arg(destination_scope)::text) AND
    EXISTS (SELECT 1 FROM storage_eligible_destinations d
        WHERE d.id = ANY(sqlc.arg(locked_dataset_ids)::text[]::uuid[])
            AND (d.provider_id, d.provider_scope, d.registry_id, d.profile) = (p.provider_id, p.provider_scope, p.registry_id, p.required_profile)) AND
    CASE WHEN t.source_id IS NOT NULL THEN
        s.piece_cid = p.piece_cid AND
        (s.provider_id, s.provider_scope) = (sqlc.arg(source_provider)::text, sqlc.arg(source_scope)::text) AND
        s.access_mode = 'public' AND s.access_scope = '' AND s.unavailable_at IS NULL AND
        s.retained_until > clock_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
        AND s.retrieval_url = sqlc.arg(source_url)::text
    ELSE sqlc.arg(route_current)::boolean AND committed.piece_cid = p.piece_cid AND
        (committed.provider_id, committed.provider_scope) = (sqlc.arg(source_provider)::text, sqlc.arg(source_scope)::text) AND
        committed.registry_id <> p.registry_id AND
        committed.access_mode = 'public' AND committed.access_scope = ''
    END AND EXISTS (SELECT 1 FROM client_protection_demand demand
        WHERE demand.piece_cid = p.piece_cid AND demand.required_profile = p.required_profile), false)::boolean AS can_issue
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
    (SELECT count(DISTINCT p.registry_id) FROM storage_established_placements p
        WHERE p.piece_cid = sqlc.arg(piece_cid) AND p.required_profile = sqlc.arg(required_profile)::text)::bigint AS established
FROM storage_staged_sources s
WHERE s.piece_cid = sqlc.arg(piece_cid) AND s.provider_id = sqlc.arg(provider_id) AND s.reference = sqlc.arg(reference)
    AND s.provider_scope = sqlc.arg(provider_scope) AND s.access_mode = sqlc.arg(access_mode) AND s.access_scope = sqlc.arg(access_scope);

-- name: FinishPull :exec
UPDATE storage_transfers SET finished_at = clock_timestamp(), failed = sqlc.arg(failed),
    result_source_id = NULLIF(sqlc.arg(source_id)::text, '')::uuid WHERE id = sqlc.arg(id)::text::uuid;

-- name: SetPlacementReady :execrows
UPDATE storage_placements p SET state = 'ready', source_id = s.id, commit_by = sqlc.arg(commit_by)
FROM storage_staged_sources s
WHERE p.id = sqlc.arg(id)::text::uuid AND p.state = 'waiting' AND p.plan_until > statement_timestamp()
    AND s.id = sqlc.arg(source_id)::text::uuid AND s.piece_cid = p.piece_cid
    AND (s.provider_id, s.provider_scope) = (p.provider_id, p.provider_scope)
    AND s.access_mode = 'public' AND s.access_scope = '' AND s.unavailable_at IS NULL AND s.retained_until > statement_timestamp()
    AND EXISTS (SELECT 1 FROM storage_eligible_destinations d
        WHERE (d.provider_id, d.provider_scope, d.registry_id, d.profile) = (p.provider_id, p.provider_scope, p.registry_id, p.required_profile))
    AND EXISTS (SELECT 1 FROM client_protection_demand demand
        WHERE demand.piece_cid = p.piece_cid AND demand.required_profile = p.required_profile)
    AND NOT EXISTS (SELECT 1 FROM storage_established_placements x
        WHERE x.piece_cid = p.piece_cid AND x.required_profile = p.required_profile AND x.registry_id = p.registry_id);

-- name: CloseWaitingPlacement :exec
UPDATE storage_placements SET state = sqlc.arg(state)::text WHERE id = sqlc.arg(id)::text::uuid AND state = 'waiting';

-- name: ReadRefresh :one
SELECT s.piece_cid, s.id::text AS source_id, s.provider_id, s.provider_scope, s.reference, r.retain_until
FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = sqlc.arg(id)::text::uuid;

-- name: LockRefreshSource :exec
SELECT s.id FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id
WHERE r.id = sqlc.arg(id)::text::uuid AND r.issued_at IS NULL FOR SHARE OF s;

-- name: RefreshIssueState :one
SELECT r.issued_at, r.provider_scope,
    (s.access_mode = 'public' AND s.access_scope = '' AND s.unavailable_at IS NULL AND s.retained_until < r.retain_until AND
    EXISTS (SELECT 1 FROM client_protection_demand demand
        WHERE demand.piece_cid = s.piece_cid AND demand.required_profile = ANY(sqlc.arg(required_profiles)::text[])
        AND (SELECT count(DISTINCT p.registry_id) FROM storage_established_placements p
            WHERE p.piece_cid = s.piece_cid AND p.required_profile = demand.required_profile) < sqlc.arg(protection_target)::bigint))::boolean AS needed
FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = sqlc.arg(id)::text::uuid;

-- name: MarkRefreshIssued :one
UPDATE storage_refreshes SET issued_at = clock_timestamp(), provider_scope = sqlc.arg(provider_scope)::text
WHERE id = sqlc.arg(id)::text::uuid RETURNING issued_at;

-- name: MarkSourceUnavailable :exec
UPDATE storage_staged_sources SET unavailable_at = sqlc.arg(issued_at)::timestamptz, wake_due = true
WHERE id = sqlc.arg(id)::text::uuid AND observed_at <= sqlc.arg(issued_at)::timestamptz AND unavailable_at IS NULL;

-- name: ExtendSourceGuarantee :exec
UPDATE storage_staged_sources SET retained_until = GREATEST(retained_until, sqlc.arg(retained_until)::timestamptz),
    observed_at = sqlc.arg(issued_at)::timestamptz, wake_due = true
WHERE id = sqlc.arg(id)::text::uuid AND unavailable_at IS NULL AND observed_at <= sqlc.arg(issued_at)::timestamptz;

-- name: FinishRefresh :exec
UPDATE storage_refreshes SET finished_at = clock_timestamp(), failed = sqlc.arg(failed)
WHERE id = sqlc.arg(id)::text::uuid;
