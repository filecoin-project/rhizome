-- name: DueBatchProvider :one
SELECT p.provider_id FROM storage_batch_ready_placements p
JOIN unnest(sqlc.arg(eligible_providers)::text[]) WITH ORDINALITY AS target(id, ordinal) ON target.id = p.provider_id
LEFT JOIN storage_dataset_slots slot ON slot.provider_id = p.provider_id
LEFT JOIN storage_datasets d ON d.id = slot.current_id
LEFT JOIN storage_backend_operations creation ON creation.id = d.id
WHERE p.retained_until > statement_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
AND coalesce(slot.retry_after <= statement_timestamp(), true)
AND (slot.current_id IS NULL OR d.ready_for_additions
    AND creation.intent ->> 'ProviderScope' = (sqlc.arg(provider_scopes)::text[])[target.ordinal::integer])
AND (SELECT count(*) FROM storage_applicable_batches b JOIN storage_backend_operations op ON op.id = b.id
    WHERE b.dataset_id = slot.current_id AND op.provider_id = p.provider_id AND op.kind = 'add'
    AND op.abandoned_at IS NULL AND op.effect_tx_hash IS NULL
    AND op.plan_until > statement_timestamp()) < sqlc.arg(max_pending)::bigint
GROUP BY p.provider_id, slot.current_id
HAVING slot.current_id IS NULL OR min(p.commit_by) <= statement_timestamp() OR
    count(DISTINCT p.commitment_root) >= sqlc.arg(batch_limit)::bigint
ORDER BY min(p.commit_by), p.provider_id LIMIT 1;

-- name: BatchCandidates :many
SELECT id::text AS id, piece_cid FROM (
    SELECT DISTINCT ON (commitment_root) id, piece_cid, commit_by
    FROM storage_batch_ready_placements
    WHERE provider_id = sqlc.arg(provider_id) AND retained_until > statement_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
    ORDER BY commitment_root, commit_by, id
) AS ready ORDER BY commit_by, ready.id LIMIT sqlc.arg(batch_limit);

-- name: RecheckBatchCandidates :many
SELECT p.id::text AS id, (p.commit_by <= statement_timestamp())::boolean AS due
FROM unnest(sqlc.arg(placement_ids)::text[]) WITH ORDINALITY AS candidate(id, entry_index)
JOIN storage_batch_ready_placements p ON p.id = candidate.id::uuid
WHERE p.retained_until > clock_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
AND (SELECT count(DISTINCT x.provider_id) FROM storage_established_placements x WHERE x.piece_cid = p.piece_cid
    AND x.provider_id = ANY(sqlc.arg(eligible_providers)::text[])) < sqlc.arg(protection_target)::bigint
ORDER BY candidate.entry_index;

-- name: EnsureSlot :exec
INSERT INTO storage_dataset_slots (provider_id) VALUES ($1) ON CONFLICT DO NOTHING;

-- name: LockSlot :one
SELECT coalesce(current_id::text, '')::text AS current_id,
    coalesce(retry_after > clock_timestamp(), false)::boolean AS cooled
FROM storage_dataset_slots WHERE provider_id = $1 FOR UPDATE;

-- name: LockDataset :one
SELECT (b.intent ->> 'ProviderScope')::text AS provider_scope, d.ready_for_additions,
    coalesce(b.effect_tx_hash, '')::text AS effect_tx_hash, coalesce(b.effect_block_hash, '')::text AS effect_block_hash,
    coalesce(b.effect_block_number, 0)::uint64 AS effect_block_number,
    coalesce(d.assigned_dataset_id, 0)::uint64 AS assigned_dataset_id, b.nonce, d.confirmation_generation
FROM storage_datasets d JOIN storage_backend_operations b ON b.id = d.id
WHERE d.id = sqlc.arg(id)::text::uuid FOR UPDATE OF d;

-- name: CountPendingBatches :one
SELECT count(*) FROM storage_applicable_batches b JOIN storage_backend_operations op ON op.id = b.id
WHERE b.dataset_id = sqlc.arg(dataset_id)::text::uuid AND op.provider_id = sqlc.arg(provider_id) AND op.kind = 'add'
AND op.abandoned_at IS NULL AND op.effect_tx_hash IS NULL AND op.plan_until > clock_timestamp();

-- name: CreateDataset :exec
INSERT INTO storage_datasets (id, provider_id) VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(provider_id));

-- name: SelectDataset :exec
UPDATE storage_dataset_slots SET current_id = sqlc.arg(dataset_id)::text::uuid, retry_after = NULL
WHERE provider_id = sqlc.arg(provider_id);

-- name: FreezeBatch :exec
INSERT INTO storage_batches (id, dataset_id, target_dataset_id, target_creation_generation)
VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(dataset_id)::text::uuid, sqlc.arg(target_dataset_id)::numeric,
    sqlc.arg(target_creation_generation));

-- name: FreezeBatchEntries :exec
INSERT INTO storage_batch_entries (batch_id, entry_index, placement_id, piece_cid)
SELECT sqlc.arg(batch_id)::text::uuid, candidate.entry_index - 1, p.id, p.piece_cid
FROM unnest(sqlc.arg(placement_ids)::text[]) WITH ORDINALITY AS candidate(placement, entry_index)
JOIN storage_placements p ON p.id = candidate.placement::uuid;

-- name: ConsumeBatchReadiness :exec
UPDATE storage_placements p SET state = NULL, plan_until = NULL, commit_by = NULL
FROM storage_batch_entries e WHERE e.batch_id = sqlc.arg(batch_id)::text::uuid AND p.id = e.placement_id;

-- name: FreezeOperation :exec
INSERT INTO storage_backend_operations (id, provider_id, kind, nonce, intent, plan_until)
VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(provider_id), sqlc.arg(kind), sqlc.arg(nonce)::numeric, sqlc.arg(intent)::jsonb,
    clock_timestamp() + sqlc.arg(plan_budget_ms)::bigint * interval '1 millisecond');
