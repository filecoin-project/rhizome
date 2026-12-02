-- name: ReadBackendWork :one
SELECT (op.kind = 'create')::boolean AS is_creation, op.provider_id, op.nonce, op.intent, op.prepared,
    coalesce(b.dataset_id, op.id)::text AS dataset, (op.issued_at IS NOT NULL)::boolean AS issued,
    coalesce(op.status_hash, '')::text AS status_hash, (op.abandoned_at IS NOT NULL)::boolean AS abandoned,
    op.plan_until, op.track_until, clock_timestamp()::timestamptz AS checked_at,
    (b.id IS NOT NULL AND slot.current_id IS DISTINCT FROM b.dataset_id)::boolean AS target_changed,
    (b.id IS NULL OR applicable.id IS NOT NULL)::boolean AS target_applies,
    coalesce(op.effect_tx_hash, '')::text AS effect_tx_hash, coalesce(op.effect_block_hash, '')::text AS effect_block_hash,
    coalesce(op.effect_block_number, 0)::uint64 AS effect_block_number,
    coalesce(d.assigned_dataset_id, b.target_dataset_id, 0)::uint64 AS dataset_id,
    coalesce(d.ready_for_additions, false)::boolean AS ready_for_additions,
    coalesce(b.assignment_first, 0)::uint64 AS assignment_first, coalesce(b.assignment_count, 0)::integer AS assignment_count
FROM storage_backend_operations op LEFT JOIN storage_batches b ON b.id = op.id
LEFT JOIN storage_datasets d ON d.id = op.id
LEFT JOIN storage_applicable_batches applicable ON applicable.id = b.id
JOIN storage_dataset_slots slot ON slot.provider_id = op.provider_id
WHERE op.id = sqlc.arg(id)::text::uuid;

-- name: BatchPieceCIDs :many
SELECT piece_cid FROM storage_batch_entries WHERE batch_id = sqlc.arg(batch_id)::text::uuid ORDER BY entry_index;

-- name: BackendIssueState :one
SELECT (issued_at IS NOT NULL OR abandoned_at IS NOT NULL)::boolean AS closed,
    (plan_until <= clock_timestamp())::boolean AS expired
FROM storage_backend_operations WHERE id = sqlc.arg(id)::text::uuid;

-- name: BatchSourcesStillReady :one
SELECT NOT EXISTS (
    SELECT 1 FROM storage_batch_entries e JOIN storage_placements p ON p.id = e.placement_id
    JOIN storage_staged_sources s ON s.id = p.source_id WHERE e.batch_id = sqlc.arg(batch_id)::text::uuid AND (
        s.unavailable_at IS NOT NULL OR s.retained_until <= clock_timestamp()
        OR NOT EXISTS (SELECT 1 FROM storage_interests i WHERE i.piece_cid = e.piece_cid AND i.protect)
        OR EXISTS (SELECT 1 FROM storage_established_placements x WHERE x.piece_cid = e.piece_cid AND x.provider_id = p.provider_id)
        OR (SELECT count(DISTINCT x.provider_id) FROM storage_established_placements x
            WHERE x.piece_cid = e.piece_cid AND x.provider_id = ANY(sqlc.arg(eligible_providers)::text[])) >= sqlc.arg(protection_target)::bigint
    ));

-- name: SetBackendPrepared :exec
UPDATE storage_backend_operations SET prepared = sqlc.arg(prepared)
WHERE id = sqlc.arg(id)::text::uuid AND prepared IS NULL;

-- name: MarkBackendIssued :exec
UPDATE storage_backend_operations SET issued_at = clock_timestamp() WHERE id = sqlc.arg(id)::text::uuid;

-- name: SaveBackendStatus :exec
UPDATE storage_backend_operations SET status_hash = sqlc.arg(status_hash)::text WHERE id = sqlc.arg(id)::text::uuid;

-- name: ClearBackendEffect :exec
UPDATE storage_backend_operations SET effect_tx_hash = NULL, effect_block_hash = NULL, effect_block_number = NULL
WHERE id = sqlc.arg(id)::text::uuid;

-- name: ClearCreationAssignment :exec
UPDATE storage_datasets SET assigned_dataset_id = NULL, ready_for_additions = false
WHERE id = sqlc.arg(id)::text::uuid;

-- name: ClearBatchAssignment :exec
UPDATE storage_batches SET assignment_first = NULL, assignment_count = NULL WHERE id = sqlc.arg(id)::text::uuid;

-- name: BatchTargetApplies :one
SELECT EXISTS (SELECT 1 FROM storage_applicable_batches WHERE id = sqlc.arg(id)::text::uuid);

-- name: LockAssignmentDataset :exec
SELECT pg_advisory_xact_lock(hashtextextended('storage backend assignment:' || sqlc.arg(dataset_id)::numeric::text, 0));

-- name: OverlappingAssignment :one
SELECT EXISTS (SELECT 1 FROM storage_applicable_batches b JOIN storage_backend_operations op ON op.id = b.id
    WHERE numrange(b.target_dataset_id, b.target_dataset_id, '[]') @> sqlc.arg(dataset_id)::numeric
    AND b.id <> sqlc.arg(id)::text::uuid AND b.assignment_first IS NOT NULL AND op.effect_tx_hash IS NOT NULL
    AND numrange(b.assignment_first, b.assignment_first + b.assignment_count, '[)')
        && numrange(sqlc.arg(first_id)::numeric, sqlc.arg(last_id)::numeric, '[]'));

-- name: SetBackendEffect :exec
UPDATE storage_backend_operations SET effect_tx_hash = sqlc.arg(tx_hash)::text,
    effect_block_hash = NULLIF(sqlc.arg(block_hash)::text, ''), effect_block_number = sqlc.narg(block_number)::numeric
WHERE id = sqlc.arg(id)::text::uuid;

-- name: SetCreationAssignment :exec
UPDATE storage_datasets SET assigned_dataset_id = sqlc.arg(dataset_id)::numeric, ready_for_additions = sqlc.arg(ready_for_additions),
    confirmation_generation = confirmation_generation + CASE WHEN assigned_dataset_id IS NULL THEN 1 ELSE 0 END
WHERE id = sqlc.arg(id)::text::uuid;

-- name: SetBatchAssignment :exec
UPDATE storage_batches SET assignment_first = sqlc.arg(assignment_first)::numeric, assignment_count = sqlc.arg(assignment_count)::integer
WHERE id = sqlc.arg(id)::text::uuid;

-- name: AbandonBackend :exec
UPDATE storage_backend_operations SET
    abandoned_at = coalesce(abandoned_at, clock_timestamp()),
    retry_after = CASE WHEN sqlc.arg(cooldown)::boolean THEN coalesce(retry_after, clock_timestamp() + sqlc.arg(retry_ms)::bigint * interval '1 millisecond') END,
    track_until = CASE WHEN sqlc.arg(track)::boolean THEN coalesce(track_until, clock_timestamp() + sqlc.arg(late_ms)::bigint * interval '1 millisecond') END
WHERE id = sqlc.arg(id)::text::uuid;

-- name: CloseDatasetSlot :exec
UPDATE storage_dataset_slots SET current_id = NULL,
    retry_after = CASE WHEN sqlc.arg(cooldown)::boolean THEN clock_timestamp() + sqlc.arg(retry_ms)::bigint * interval '1 millisecond' END
WHERE current_id = sqlc.arg(id)::text::uuid;

-- name: WakeBatchPieces :exec
UPDATE storage_pieces p SET plan_after = LEAST(plan_after, statement_timestamp())
FROM storage_batch_entries e WHERE e.batch_id = sqlc.arg(batch_id)::text::uuid AND p.piece_cid = e.piece_cid;
