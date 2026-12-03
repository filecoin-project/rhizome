-- name: ReadBackendWork :one
SELECT d.provider_id, d.payee, b.nonce, b.prepared,
    (b.issued_at IS NOT NULL)::boolean AS issued,
    coalesce(b.status_hash, '')::text AS status_hash, (b.abandoned_at IS NOT NULL)::boolean AS abandoned,
    b.plan_until, b.track_until, clock_timestamp()::timestamptz AS checked_at,
    (d.lost_at IS NULL)::boolean AS target_applies,
    d.profile AS required_profile, d.client_dataset_id, b.dataset_id::text AS dataset,
    d.creation_tx_hash, d.creation_block_hash, d.creation_block_number,
    coalesce(b.effect_tx_hash, '')::text AS effect_tx_hash, b.audit_after, b.status_disagrees,
    d.assigned_dataset_id AS dataset_id,
    coalesce(b.assignment_first, 0)::uint64 AS assignment_first, coalesce(b.assignment_count, 0)::integer AS assignment_count
FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
WHERE b.id = sqlc.arg(id)::text::uuid;

-- name: BatchEntries :many
SELECT entry_index, piece_cid FROM storage_batch_entries
WHERE batch_id = sqlc.arg(batch_id)::text::uuid ORDER BY entry_index;

-- name: LockBatchTarget :one
SELECT (d.lost_at IS NULL)::boolean AS applies, d.accepts_additions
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

-- name: MarkBackendIssued :exec
UPDATE storage_batches SET issued_at = clock_timestamp(), prepared = sqlc.arg(prepared)::bytea
WHERE id = sqlc.arg(id)::text::uuid;

-- name: SaveBackendStatus :exec
UPDATE storage_batches SET status_hash = sqlc.arg(status_hash)::text WHERE id = sqlc.arg(id)::text::uuid;

-- name: ClearBackendEffect :exec
UPDATE storage_batches SET effect_tx_hash = NULL, audit_after = NULL, status_disagrees = false,
    assignment_first = NULL, assignment_count = NULL
WHERE id = sqlc.arg(id)::text::uuid;

-- name: OverlappingAssignment :one
-- The maximum stored assignment_count (32) gives the earliest possible overlapping start.
-- Do all range arithmetic in numeric, including the exclusive end past max uint64.
SELECT EXISTS (SELECT 1 FROM storage_batches b
    WHERE b.dataset_id = sqlc.arg(dataset_id)::text::uuid
    AND b.id <> sqlc.arg(id)::text::uuid AND b.assignment_first IS NOT NULL
    AND b.assignment_first >= sqlc.arg(first_id)::numeric - 31
    AND b.assignment_first < sqlc.arg(first_id)::numeric + sqlc.arg(assignment_count)::integer
    AND b.assignment_first + b.assignment_count > sqlc.arg(first_id)::numeric);

-- name: SetBackendEffect :exec
UPDATE storage_batches SET effect_tx_hash = sqlc.arg(tx_hash)::text,
    audit_after = clock_timestamp(),
    assignment_first = sqlc.arg(assignment_first)::numeric, assignment_count = sqlc.arg(assignment_count)::integer
WHERE id = sqlc.arg(id)::text::uuid;

-- name: SetBackendDisagreement :one
UPDATE storage_batches SET status_disagrees = sqlc.arg(disagrees)::boolean,
    audit_after = CASE WHEN sqlc.arg(disagrees)::boolean THEN clock_timestamp() ELSE audit_after END
WHERE id = sqlc.arg(id)::text::uuid
RETURNING (audit_after IS NOT NULL)::boolean AS audit_due;

-- name: RequestBackendAudit :exec
WITH audit AS (
    UPDATE storage_batches SET audit_after = clock_timestamp()
    WHERE id = sqlc.arg(id)::text::uuid AND effect_tx_hash IS NOT NULL
    RETURNING id
)
UPDATE storage_io w SET due_at = least(w.due_at, clock_timestamp()) FROM audit WHERE w.id = audit.id;

-- name: CompleteBackendAudit :execrows
UPDATE storage_batches SET audit_after = NULL
WHERE id = sqlc.arg(id)::text::uuid AND audit_after = sqlc.arg(audit_after)::timestamptz;

-- name: AbandonBackend :one
UPDATE storage_batches SET
    abandoned_at = coalesce(abandoned_at, LEAST(plan_until, clock_timestamp())),
    retry_after = CASE WHEN sqlc.arg(cooldown)::boolean THEN coalesce(retry_after,
        LEAST(plan_until, clock_timestamp()) + interval '1 minute') END,
    track_until = CASE WHEN sqlc.arg(track)::boolean THEN coalesce(track_until,
        LEAST(plan_until, clock_timestamp()) + sqlc.arg(late_ms)::bigint * interval '1 millisecond') END
WHERE id = sqlc.arg(id)::text::uuid
RETURNING coalesce(track_until > clock_timestamp(), false)::boolean AS should_track;
