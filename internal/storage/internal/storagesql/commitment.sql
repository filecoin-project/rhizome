-- name: ReadBackendWork :one
SELECT d.provider_id, d.payee, b.nonce, b.prepared, pin.chain_id, pin.fwss, pin.verifier, pin.filecoin_pay, pin.payer,
    (b.issued_at IS NOT NULL)::boolean AS issued,
    coalesce(b.status_hash, '')::text AS status_hash, (b.abandoned_at IS NOT NULL)::boolean AS abandoned,
    b.plan_until, b.track_until, clock_timestamp()::timestamptz AS checked_at,
    (d.lost_at IS NULL)::boolean AS target_applies,
    b.required_profile, d.client_dataset_id, b.dataset_id::text AS dataset,
    d.creation_tx_hash, d.creation_block_hash, d.creation_block_number,
    coalesce(b.effect_tx_hash, '')::text AS effect_tx_hash, coalesce(b.effect_block_hash, '')::text AS effect_block_hash,
    coalesce(b.effect_block_number, 0)::uint64 AS effect_block_number,
    b.target_dataset_id AS dataset_id,
    coalesce(b.assignment_first, 0)::uint64 AS assignment_first, coalesce(b.assignment_count, 0)::integer AS assignment_count
FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
CROSS JOIN storage_backend_binding pin
WHERE b.id = sqlc.arg(id)::text::uuid;

-- name: BatchPieceCIDs :many
SELECT piece_cid FROM storage_batch_entries WHERE batch_id = sqlc.arg(batch_id)::text::uuid ORDER BY entry_index;

-- name: LockBatchTarget :one
SELECT (d.lost_at IS NULL)::boolean AS applies,
    coalesce(b.frozen_at > d.new_work_after, false)::boolean AS accepts_additions
FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
WHERE b.id = sqlc.arg(id)::text::uuid FOR UPDATE OF d;

-- name: LockBatchSources :exec
SELECT s.id FROM storage_batch_entries e
JOIN storage_staged_sources s ON s.id = e.source_id
WHERE e.batch_id = sqlc.arg(batch_id)::text::uuid
ORDER BY s.piece_cid, s.provider_id COLLATE "C", s.reference COLLATE "C",
    s.access_mode COLLATE "C", s.access_scope COLLATE "C" FOR SHARE OF s;

-- name: BackendIssueState :one
SELECT (issued_at IS NOT NULL OR abandoned_at IS NOT NULL)::boolean AS closed,
    (plan_until <= clock_timestamp())::boolean AS expired
FROM storage_batches WHERE id = sqlc.arg(id)::text::uuid;

-- name: BatchCanIssue :one
SELECT NOT EXISTS (
    SELECT 1 FROM storage_batch_entries e
    JOIN storage_batches b ON b.id = e.batch_id
    JOIN storage_datasets d ON d.id = b.dataset_id
    JOIN storage_staged_sources s ON s.id = e.source_id WHERE e.batch_id = sqlc.arg(batch_id)::text::uuid AND (
        s.unavailable_at IS NOT NULL OR s.retained_until <= clock_timestamp()
        OR s.provider_id <> d.provider_id OR s.access_mode <> 'public'
    ));

-- name: SetBackendPrepared :exec
UPDATE storage_batches SET prepared = sqlc.arg(prepared)
WHERE id = sqlc.arg(id)::text::uuid AND prepared IS NULL;

-- name: MarkBackendIssued :exec
UPDATE storage_batches SET issued_at = clock_timestamp() WHERE id = sqlc.arg(id)::text::uuid;

-- name: SaveBackendStatus :exec
UPDATE storage_batches SET status_hash = sqlc.arg(status_hash)::text WHERE id = sqlc.arg(id)::text::uuid;

-- name: ClearBackendEffect :exec
UPDATE storage_batches SET effect_tx_hash = NULL, effect_block_hash = NULL, effect_block_number = NULL,
    assignment_first = NULL, assignment_count = NULL
WHERE id = sqlc.arg(id)::text::uuid;

-- name: LockAssignmentDataset :exec
SELECT pg_advisory_xact_lock(hashtextextended('storage backend assignment:' || sqlc.arg(dataset_id)::numeric::text, 0));

-- name: OverlappingAssignment :one
SELECT EXISTS (SELECT 1 FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
    WHERE numrange(b.target_dataset_id, b.target_dataset_id, '[]') @> sqlc.arg(dataset_id)::numeric
    AND d.lost_at IS NULL AND b.id <> sqlc.arg(id)::text::uuid AND b.assignment_first IS NOT NULL
    AND numrange(b.assignment_first, b.assignment_first + b.assignment_count, '[)')
        && numrange(sqlc.arg(first_id)::numeric, sqlc.arg(last_id)::numeric, '[]'));

-- name: SetBackendEffect :exec
UPDATE storage_batches SET effect_tx_hash = sqlc.arg(tx_hash)::text,
    effect_block_hash = NULLIF(sqlc.arg(block_hash)::text, ''), effect_block_number = sqlc.narg(block_number)::numeric,
    assignment_first = sqlc.arg(assignment_first)::numeric, assignment_count = sqlc.arg(assignment_count)::integer
WHERE id = sqlc.arg(id)::text::uuid;

-- name: AbandonBackend :one
UPDATE storage_batches SET
    abandoned_at = coalesce(abandoned_at, LEAST(plan_until, clock_timestamp())),
    retry_after = CASE WHEN sqlc.arg(cooldown)::boolean THEN coalesce(retry_after,
        LEAST(plan_until, clock_timestamp()) + interval '1 minute') END,
    track_until = CASE WHEN sqlc.arg(track)::boolean THEN coalesce(track_until,
        LEAST(plan_until, clock_timestamp()) + sqlc.arg(late_ms)::bigint * interval '1 millisecond') END
WHERE id = sqlc.arg(id)::text::uuid
RETURNING coalesce(track_until > clock_timestamp(), false)::boolean AS should_track;
