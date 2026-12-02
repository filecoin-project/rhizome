-- name: InsertRegistration :exec
INSERT INTO storage_datasets (provider_id, profile, payer, payee,
    assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number)
VALUES (sqlc.arg(provider_id), sqlc.arg(profile),
    sqlc.arg(payer), sqlc.arg(payee), sqlc.arg(assigned_dataset_id)::numeric, sqlc.arg(client_dataset_id)::"numeric",
    sqlc.arg(creation_tx_hash), sqlc.arg(creation_block_hash), sqlc.arg(creation_block_number)::numeric)
ON CONFLICT (assigned_dataset_id, creation_tx_hash, creation_block_hash) DO NOTHING;

-- name: RegistrationID :one
SELECT id::text FROM storage_datasets WHERE provider_id = sqlc.arg(provider_id)
    AND profile = sqlc.arg(profile)
    AND payer = sqlc.arg(payer) AND payee = sqlc.arg(payee) AND assigned_dataset_id = sqlc.arg(assigned_dataset_id)::numeric
    AND client_dataset_id = sqlc.arg(client_dataset_id)::"numeric" AND creation_tx_hash = sqlc.arg(creation_tx_hash)
    AND creation_block_hash = sqlc.arg(creation_block_hash) AND creation_block_number = sqlc.arg(creation_block_number)::numeric;

-- name: SetRegistrationEligibility :execrows
UPDATE storage_datasets SET eligible = sqlc.arg(eligible),
    last_disabled_at = CASE WHEN NOT sqlc.arg(eligible)::boolean AND eligible THEN clock_timestamp() ELSE last_disabled_at END
WHERE id = sqlc.arg(id)::text::uuid AND lost_at IS NULL;

-- name: MarkRegistrationLost :execrows
UPDATE storage_datasets SET eligible = false, lost_at = coalesce(lost_at, clock_timestamp()) WHERE id = sqlc.arg(id)::text::uuid;

-- name: WakeUnissuedRegistrationBatches :exec
UPDATE storage_io w SET due_at = least(w.due_at, clock_timestamp()) FROM storage_batches b
WHERE w.id = b.id AND b.dataset_id = sqlc.arg(id)::text::uuid
    AND b.issued_at IS NULL AND b.abandoned_at IS NULL;

-- name: EligibleDestinations :one
SELECT count(DISTINCT d.provider_id) FROM storage_eligible_destinations d
JOIN ROWS FROM (unnest(sqlc.arg(providers)::text[]), unnest(sqlc.arg(payees)::text[])) AS cfg(id, payee)
    ON (cfg.id, lower(cfg.payee)) = (d.provider_id, d.payee)
WHERE d.profile = sqlc.arg(profile);
