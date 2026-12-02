-- name: ReadPull :one
SELECT t.piece_cid, t.required_profile, t.provider_id, t.source_url,
    coalesce(s.provider_id, d.provider_id, '')::text AS source_provider
FROM storage_transfers t
LEFT JOIN storage_staged_sources s ON s.id = t.source_id
LEFT JOIN storage_batch_entries e ON e.id = t.source_entry_id
LEFT JOIN storage_batches b ON b.id = e.batch_id
LEFT JOIN storage_datasets d ON d.id = b.dataset_id
WHERE t.id = sqlc.arg(id)::text::uuid;

-- name: LockPullDatasets :many
SELECT d.id::text AS id FROM storage_transfers t
LEFT JOIN storage_batch_entries e ON e.id = t.source_entry_id
LEFT JOIN storage_batches b ON b.id = e.batch_id
JOIN storage_datasets d ON d.id = b.dataset_id OR (
    (d.provider_id, d.profile) = (t.provider_id, t.required_profile)
        AND d.payee = sqlc.arg(payee)::text AND d.new_work_after IS NOT NULL)
WHERE t.id = sqlc.arg(id)::text::uuid AND t.issued_at IS NULL
ORDER BY d.id FOR SHARE OF d;

-- name: LockPullStagedSource :exec
SELECT s.id FROM storage_transfers t JOIN storage_staged_sources s ON s.id = t.source_id
WHERE t.id = sqlc.arg(id)::text::uuid AND t.issued_at IS NULL FOR SHARE OF s;

-- name: PullIssueState :one
SELECT t.issued_at, coalesce(t.plan_until > clock_timestamp() AND
    EXISTS (SELECT 1 FROM storage_datasets d
        WHERE d.id = ANY(sqlc.arg(locked_dataset_ids)::text[]::uuid[]) AND d.new_work_after IS NOT NULL
            AND d.payee = sqlc.arg(payee)::text AND (d.provider_id, d.profile) = (t.provider_id, t.required_profile)) AND
    CASE WHEN t.source_id IS NOT NULL THEN
        s.provider_id <> t.provider_id AND s.access_mode = 'public' AND s.unavailable_at IS NULL AND
        s.retained_until > clock_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
        AND t.source_url = coalesce(nullif(sqlc.arg(current_route)::text, ''), s.retrieval_url)
    ELSE t.source_url = sqlc.arg(current_route)::text AND
        committed.provider_id <> t.provider_id AND committed.access_mode = 'public'
    END AND EXISTS (SELECT 1 FROM client_protection_demand demand
        WHERE (demand.piece_cid, demand.required_profile) = (t.piece_cid, t.required_profile))
    AND (SELECT count(*) FILTER (WHERE c.established) FROM storage_coverage c
        WHERE (c.piece_cid, c.required_profile) = (t.piece_cid, t.required_profile)
        HAVING NOT coalesce(bool_or(c.established AND c.provider_id = t.provider_id), false)) < sqlc.arg(protection_target)::bigint,
    false)::boolean AS can_issue
FROM storage_transfers t
LEFT JOIN storage_staged_sources s ON s.id = t.source_id
LEFT JOIN storage_established_placements committed ON committed.id = t.source_entry_id
WHERE t.id = sqlc.arg(id)::text::uuid;

-- name: MarkPullIssued :one
UPDATE storage_transfers SET issued_at = clock_timestamp() WHERE id = sqlc.arg(id)::text::uuid
RETURNING issued_at;

-- name: FinishPull :exec
UPDATE storage_transfers SET finished_at = clock_timestamp(), failed = sqlc.arg(failed) WHERE id = sqlc.arg(id)::text::uuid;

-- name: ReadRefresh :one
SELECT s.piece_cid, s.id::text AS source_id, s.provider_id, s.reference, r.retain_until
FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = sqlc.arg(id)::text::uuid;

-- name: LockRefreshSource :exec
SELECT s.id FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id
WHERE r.id = sqlc.arg(id)::text::uuid AND r.issued_at IS NULL FOR SHARE OF s;

-- name: RefreshIssueState :one
SELECT r.issued_at,
    (s.access_mode = 'public' AND s.unavailable_at IS NULL AND s.retained_until < r.retain_until AND
    EXISTS (SELECT 1 FROM client_protection_demand demand
        WHERE demand.piece_cid = s.piece_cid
        AND (SELECT count(*) FROM storage_coverage c
            WHERE (c.piece_cid, c.required_profile) = (s.piece_cid, demand.required_profile) AND c.established)
            < sqlc.arg(protection_target)::bigint))::boolean AS needed
FROM storage_refreshes r JOIN storage_staged_sources s ON s.id = r.source_id WHERE r.id = sqlc.arg(id)::text::uuid;

-- name: MarkRefreshIssued :one
UPDATE storage_refreshes SET issued_at = clock_timestamp()
WHERE id = sqlc.arg(id)::text::uuid RETURNING issued_at;

-- name: MarkSourceUnavailable :exec
UPDATE storage_staged_sources SET unavailable_at = sqlc.arg(issued_at)::timestamptz
WHERE id = sqlc.arg(id)::text::uuid AND observed_at <= sqlc.arg(issued_at)::timestamptz AND unavailable_at IS NULL;

-- name: ExtendSourceGuarantee :exec
UPDATE storage_staged_sources SET retained_until = GREATEST(retained_until, sqlc.arg(retained_until)::timestamptz),
    observed_at = sqlc.arg(issued_at)::timestamptz
WHERE id = sqlc.arg(id)::text::uuid AND unavailable_at IS NULL AND observed_at <= sqlc.arg(issued_at)::timestamptz;

-- name: FinishRefresh :exec
UPDATE storage_refreshes SET finished_at = clock_timestamp()
WHERE id = sqlc.arg(id)::text::uuid;
