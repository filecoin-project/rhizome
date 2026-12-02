-- name: DueBatchDestination :one
SELECT p.provider_id, p.provider_scope, p.required_profile, p.registry_id::uint64 AS registry_id
FROM storage_batch_ready_placements p
JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(provider_scopes)::text[])) AS target(id, scope)
    ON (target.id, target.scope) = (p.provider_id, p.provider_scope)
WHERE p.retained_until > statement_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
AND EXISTS (SELECT 1 FROM storage_eligible_destinations d
    WHERE (d.provider_id, d.provider_scope, d.registry_id, d.profile) = (p.provider_id, p.provider_scope, p.registry_id, p.required_profile))
GROUP BY p.provider_id, p.provider_scope, p.required_profile, p.registry_id
HAVING (min(p.commit_by) <= statement_timestamp() OR count(DISTINCT p.commitment_root) >= sqlc.arg(batch_limit)::bigint)
AND (SELECT count(*) FROM storage_datasets d JOIN storage_batches b ON b.dataset_id = d.id
    WHERE (d.provider_id, d.provider_scope, d.profile) = (p.provider_id, p.provider_scope, p.required_profile)
    AND d.lost_at IS NULL AND b.abandoned_at IS NULL AND b.effect_tx_hash IS NULL
    AND (b.issued_at IS NOT NULL OR b.frozen_at > d.new_work_after)
    AND b.plan_until > statement_timestamp()) < sqlc.arg(max_pending)::bigint
ORDER BY min(p.commit_by), p.provider_id, p.provider_scope, p.required_profile, p.registry_id LIMIT 1;

-- name: BatchCandidates :many
SELECT id::text AS id, piece_cid FROM (
    SELECT DISTINCT ON (commitment_root) id, piece_cid, commit_by
    FROM storage_batch_ready_placements
    WHERE provider_id = sqlc.arg(provider_id) AND provider_scope = sqlc.arg(provider_scope)
    AND required_profile = sqlc.arg(required_profile)
    AND registry_id = sqlc.arg(registry_id)::numeric
    AND retained_until > statement_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
    ORDER BY commitment_root, commit_by, id
) AS ready ORDER BY commit_by, ready.id LIMIT sqlc.arg(batch_limit);

-- name: LockBatchCandidateSources :exec
SELECT s.id FROM unnest(sqlc.arg(placement_ids)::text[]) AS candidate(id)
JOIN storage_placements p ON p.id = candidate.id::uuid
JOIN storage_staged_sources s ON s.id = p.source_id
ORDER BY s.piece_cid, s.provider_id COLLATE "C", s.provider_scope COLLATE "C",
    s.reference COLLATE "C", s.access_mode COLLATE "C", s.access_scope COLLATE "C" FOR SHARE OF s;

-- name: RecheckBatchCandidates :many
SELECT p.id::text AS id, (p.commit_by <= statement_timestamp())::boolean AS due
FROM unnest(sqlc.arg(placement_ids)::text[]) WITH ORDINALITY AS candidate(id, entry_index)
JOIN storage_batch_ready_placements p ON p.id = candidate.id::uuid
WHERE p.retained_until > clock_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
AND (SELECT count(DISTINCT x.registry_id) FROM storage_established_placements x
    WHERE (x.piece_cid, x.required_profile) = (p.piece_cid, p.required_profile)) < sqlc.arg(protection_target)::bigint
ORDER BY candidate.entry_index;

-- name: LockBatchDestination :exec
SELECT pg_advisory_xact_lock(hashtextextended(
    json_build_array('storage batch destination', sqlc.arg(provider_id)::text,
        sqlc.arg(provider_scope)::text, sqlc.arg(required_profile)::text)::text, 0));

-- name: LockNextDataset :one
SELECT id::text AS id, assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number
FROM storage_datasets
WHERE provider_id = sqlc.arg(provider_id) AND provider_scope = sqlc.arg(provider_scope)
AND profile = sqlc.arg(required_profile) AND new_work_after IS NOT NULL
AND registry_id = sqlc.arg(registry_id)::numeric
ORDER BY last_selected_at NULLS FIRST, id LIMIT 1 FOR UPDATE;

-- name: CountPendingBatches :one
SELECT count(*) FROM storage_datasets d JOIN storage_batches b ON b.dataset_id = d.id
WHERE d.provider_id = sqlc.arg(provider_id) AND d.provider_scope = sqlc.arg(provider_scope)
AND d.profile = sqlc.arg(required_profile) AND d.lost_at IS NULL
AND b.abandoned_at IS NULL AND b.effect_tx_hash IS NULL AND b.plan_until > clock_timestamp()
AND (b.issued_at IS NOT NULL OR b.frozen_at > d.new_work_after);

-- name: SelectDataset :exec
UPDATE storage_datasets SET last_selected_at = clock_timestamp() WHERE id = sqlc.arg(id)::text::uuid;

-- name: FreezeBatch :exec
INSERT INTO storage_batches (id, dataset_id, target_dataset_id, required_profile, nonce, intent, plan_until)
VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(dataset_id)::text::uuid, sqlc.arg(target_dataset_id)::numeric, sqlc.arg(required_profile),
    sqlc.arg(nonce)::numeric, sqlc.arg(intent)::jsonb,
    clock_timestamp() + sqlc.arg(plan_budget_ms)::bigint * interval '1 millisecond');

-- name: FreezeBatchEntries :exec
INSERT INTO storage_batch_entries (batch_id, entry_index, placement_id, piece_cid)
SELECT sqlc.arg(batch_id)::text::uuid, candidate.entry_index - 1, p.id, p.piece_cid
FROM unnest(sqlc.arg(placement_ids)::text[]) WITH ORDINALITY AS candidate(placement, entry_index)
JOIN storage_placements p ON p.id = candidate.placement::uuid;

-- name: ConsumeBatchReadiness :exec
UPDATE storage_placements p SET state = NULL, plan_until = NULL, commit_by = NULL
FROM storage_batch_entries e WHERE e.batch_id = sqlc.arg(batch_id)::text::uuid AND p.id = e.placement_id;
