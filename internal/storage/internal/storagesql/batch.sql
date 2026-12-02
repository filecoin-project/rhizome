-- name: DueBatchDestination :one
SELECT p.provider_id, p.required_profile, p.payee
FROM storage_batch_ready p
JOIN ROWS FROM (unnest(sqlc.arg(eligible_providers)::text[]), unnest(sqlc.arg(eligible_payees)::text[])) AS cfg(id, payee)
    ON (cfg.id, cfg.payee) = (p.provider_id, p.payee)
WHERE p.covered < sqlc.arg(protection_target)::bigint
AND p.retained_until > statement_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
GROUP BY p.provider_id, p.required_profile, p.payee
HAVING (min(p.commit_by) <= statement_timestamp() OR count(DISTINCT p.commitment_root) >= sqlc.arg(batch_limit)::bigint)
AND (SELECT count(*) FROM storage_datasets d JOIN storage_batches b ON b.dataset_id = d.id
    WHERE (d.provider_id, d.profile) = (p.provider_id, p.required_profile)
    AND d.lost_at IS NULL AND b.abandoned_at IS NULL AND b.effect_tx_hash IS NULL
    AND (b.issued_at IS NOT NULL OR b.frozen_at > d.new_work_after)
    AND b.plan_until > statement_timestamp()) < sqlc.arg(max_pending)::bigint
ORDER BY min(p.commit_by), p.provider_id, p.required_profile LIMIT 1;

-- name: BatchCandidates :many
SELECT id::text AS id, piece_cid FROM (
    SELECT DISTINCT ON (commitment_root) id, piece_cid, commit_by
    FROM storage_batch_ready
    WHERE provider_id = sqlc.arg(provider_id) AND required_profile = sqlc.arg(required_profile)
    AND payee = sqlc.arg(payee) AND covered < sqlc.arg(protection_target)::bigint
    AND retained_until > statement_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
    ORDER BY commitment_root, commit_by, retained_until DESC, id
) AS ready ORDER BY commit_by, ready.id LIMIT sqlc.arg(batch_limit);

-- name: LockBatchCandidateSources :exec
SELECT s.id FROM unnest(sqlc.arg(source_ids)::text[]) AS candidate(id)
JOIN storage_staged_sources s ON s.id = candidate.id::uuid
ORDER BY s.piece_cid, s.provider_id COLLATE "C", s.reference COLLATE "C",
    s.access_mode COLLATE "C", s.access_scope COLLATE "C" FOR SHARE OF s;

-- name: RecheckBatchCandidates :many
SELECT p.id::text AS id, p.piece_cid, (p.commit_by <= statement_timestamp())::boolean AS due
FROM unnest(sqlc.arg(source_ids)::text[]) WITH ORDINALITY AS candidate(id, entry_index)
JOIN storage_batch_ready p ON p.id = candidate.id::uuid
WHERE p.required_profile = sqlc.arg(required_profile) AND p.payee = sqlc.arg(payee)
    AND p.covered < sqlc.arg(protection_target)::bigint
    AND p.retained_until > clock_timestamp() + sqlc.arg(ready_margin_ms)::bigint * interval '1 millisecond'
ORDER BY candidate.entry_index;

-- name: LockBatchDestination :exec
SELECT pg_advisory_xact_lock(hashtextextended(
    json_build_array('storage batch destination', sqlc.arg(provider_id)::text, sqlc.arg(required_profile)::text)::text, 0));

-- name: LockNextDataset :one
SELECT id::text AS id, assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number
FROM storage_datasets
WHERE provider_id = sqlc.arg(provider_id)
AND profile = sqlc.arg(required_profile) AND new_work_after IS NOT NULL
AND payee = sqlc.arg(payee)
ORDER BY last_selected_at NULLS FIRST, id LIMIT 1 FOR UPDATE;

-- name: CountPendingBatches :one
SELECT count(*) FROM storage_datasets d JOIN storage_batches b ON b.dataset_id = d.id
WHERE d.provider_id = sqlc.arg(provider_id)
AND d.profile = sqlc.arg(required_profile) AND d.lost_at IS NULL
AND b.abandoned_at IS NULL AND b.effect_tx_hash IS NULL AND b.plan_until > clock_timestamp()
AND (b.issued_at IS NOT NULL OR b.frozen_at > d.new_work_after);

-- name: SelectDataset :exec
UPDATE storage_datasets SET last_selected_at = clock_timestamp() WHERE id = sqlc.arg(id)::text::uuid;

-- name: FreezeBatch :exec
INSERT INTO storage_batches (id, dataset_id, target_dataset_id, required_profile, nonce, plan_until)
VALUES (sqlc.arg(id)::text::uuid, sqlc.arg(dataset_id)::text::uuid, sqlc.arg(target_dataset_id)::numeric, sqlc.arg(required_profile),
    sqlc.arg(nonce)::numeric,
    clock_timestamp() + sqlc.arg(plan_budget_ms)::bigint * interval '1 millisecond');

-- name: FreezeBatchEntries :exec
INSERT INTO storage_batch_entries (batch_id, entry_index, source_id, piece_cid)
SELECT sqlc.arg(batch_id)::text::uuid, candidate.entry_index - 1, s.id, s.piece_cid
FROM unnest(sqlc.arg(source_ids)::text[]) WITH ORDINALITY AS candidate(source, entry_index)
JOIN storage_staged_sources s ON s.id = candidate.source::uuid;
