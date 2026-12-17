-- name: InsertRegistration :exec
INSERT INTO storage_datasets (provider_id, profile, payee,
    assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number)
VALUES (sqlc.arg(provider_id), sqlc.arg(profile),
    sqlc.arg(payee), sqlc.arg(assigned_dataset_id)::numeric, sqlc.arg(client_dataset_id)::"numeric",
    sqlc.arg(creation_tx_hash), sqlc.arg(creation_block_hash), sqlc.arg(creation_block_number)::numeric)
ON CONFLICT (assigned_dataset_id, creation_tx_hash, creation_block_hash) DO NOTHING;

-- name: RegistrationID :one
SELECT id::text FROM storage_datasets WHERE provider_id = sqlc.arg(provider_id)
    AND profile = sqlc.arg(profile)
    AND payee = sqlc.arg(payee) AND assigned_dataset_id = sqlc.arg(assigned_dataset_id)::numeric
    AND client_dataset_id = sqlc.arg(client_dataset_id)::"numeric" AND creation_tx_hash = sqlc.arg(creation_tx_hash)
    AND creation_block_hash = sqlc.arg(creation_block_hash) AND creation_block_number = sqlc.arg(creation_block_number)::numeric;

-- name: SetRegistrationEligibility :execrows
UPDATE storage_datasets SET eligible = sqlc.arg(eligible)
WHERE id = sqlc.arg(id)::text::uuid AND lost_at IS NULL;

-- name: LockLossProtection :many
-- Only the reporter and unissued batches are mutated. Other placements stop
-- counting through the registration and retain their own reconciliation work.
SELECT locked.batch_id::text AS batch_id FROM (
    SELECT b.id AS batch_id
    FROM storage_batches b JOIN storage_datasets d ON d.id = b.dataset_id
    JOIN storage_batch_entries e ON e.batch_id = b.id
    JOIN piece_work p ON (p.piece_cid, p.required_profile) = (e.piece_cid, d.profile)
    WHERE b.dataset_id = sqlc.arg(dataset_id)::text::uuid
        AND (b.id = nullif(sqlc.arg(reporter)::text, '')::uuid OR (b.issued_at IS NULL AND b.abandoned_at IS NULL))
    ORDER BY p.piece_cid, p.required_profile FOR UPDATE OF p
) locked GROUP BY locked.batch_id ORDER BY locked.batch_id;

-- name: LockRegistration :one
SELECT id::text FROM storage_datasets WHERE id = sqlc.arg(id)::text::uuid FOR UPDATE;

-- name: LockLossBatches :many
SELECT id::text FROM storage_batches
WHERE dataset_id = sqlc.arg(dataset_id)::text::uuid
    AND (id = nullif(sqlc.arg(reporter)::text, '')::uuid OR (issued_at IS NULL AND abandoned_at IS NULL))
ORDER BY storage_batches.id FOR UPDATE;

-- name: LockLossIO :exec
SELECT id FROM storage_io WHERE id IN (SELECT unnest(sqlc.arg(batch_ids)::text[])::uuid)
ORDER BY id FOR UPDATE;

-- name: MarkRegistrationLost :exec
UPDATE storage_datasets SET eligible = false, lost_at = coalesce(lost_at, clock_timestamp()) WHERE id = sqlc.arg(id)::text::uuid;

-- name: AbandonUnissuedRegistrationBatches :exec
WITH closed AS (
    UPDATE storage_batches SET abandoned_at = clock_timestamp()
    WHERE dataset_id = sqlc.arg(id)::text::uuid AND issued_at IS NULL AND abandoned_at IS NULL
    RETURNING id
)
UPDATE storage_io w SET due_at = NULL, lease_until = NULL FROM closed WHERE w.id = closed.id;

-- name: EligibleDestinations :one
SELECT count(DISTINCT d.provider_id) FROM storage_eligible_destinations d
JOIN ROWS FROM (unnest(sqlc.arg(providers)::text[]), unnest(sqlc.arg(payees)::text[])) AS cfg(id, payee)
    ON (cfg.id, lower(cfg.payee)) = (d.provider_id, d.payee)
WHERE d.profile = sqlc.arg(profile);
