-- name: InsertRegistration :exec
INSERT INTO storage_datasets (provider_id, provider_scope, registry_id, profile, payer, payee,
    assigned_dataset_id, client_dataset_id, creation_tx_hash, creation_block_hash, creation_block_number)
VALUES (sqlc.arg(provider_id), sqlc.arg(provider_scope), sqlc.arg(registry_id)::numeric, sqlc.arg(profile),
    sqlc.arg(payer), sqlc.arg(payee), sqlc.arg(assigned_dataset_id)::numeric, sqlc.arg(client_dataset_id)::numeric,
    sqlc.arg(creation_tx_hash), sqlc.arg(creation_block_hash), sqlc.arg(creation_block_number)::numeric)
ON CONFLICT (assigned_dataset_id, creation_tx_hash, creation_block_hash) DO NOTHING;

-- name: RegistrationID :one
SELECT id::text FROM storage_datasets WHERE provider_id = sqlc.arg(provider_id)
    AND provider_scope = sqlc.arg(provider_scope) AND registry_id = sqlc.arg(registry_id)::numeric AND profile = sqlc.arg(profile)
    AND payer = sqlc.arg(payer) AND payee = sqlc.arg(payee) AND assigned_dataset_id = sqlc.arg(assigned_dataset_id)::numeric
    AND client_dataset_id = sqlc.arg(client_dataset_id)::numeric AND creation_tx_hash = sqlc.arg(creation_tx_hash)
    AND creation_block_hash = sqlc.arg(creation_block_hash) AND creation_block_number = sqlc.arg(creation_block_number)::numeric;

-- name: SetRegistrationEligibility :execrows
UPDATE storage_datasets SET eligible = sqlc.arg(eligible),
    last_disabled_at = CASE WHEN NOT sqlc.arg(eligible)::boolean AND eligible THEN clock_timestamp() ELSE last_disabled_at END
WHERE id = sqlc.arg(id)::text::uuid AND lost_at IS NULL;

-- name: MarkRegistrationLost :execrows
UPDATE storage_datasets SET eligible = false, lost_at = coalesce(lost_at, clock_timestamp()) WHERE id = sqlc.arg(id)::text::uuid;

-- name: WakeRegistrationEntries :exec
UPDATE storage_batch_entries e SET source_wake_due = true FROM storage_batches b
WHERE b.dataset_id = sqlc.arg(id)::text::uuid AND b.id = e.batch_id
    AND (b.issued_at IS NULL AND b.abandoned_at IS NULL OR sqlc.arg(loss)::boolean AND b.assignment_count IS NOT NULL);

-- name: WakeUnissuedRegistrationBatches :exec
UPDATE storage_io w SET due_at = least(w.due_at, clock_timestamp()) FROM storage_batches b
WHERE w.id = b.id AND b.dataset_id = sqlc.arg(id)::text::uuid
    AND b.issued_at IS NULL AND b.abandoned_at IS NULL;

-- name: EligibleDestinations :one
SELECT count(DISTINCT d.registry_id) FROM storage_eligible_destinations d
JOIN ROWS FROM (unnest(sqlc.arg(providers)::text[]), unnest(sqlc.arg(scopes)::text[])) AS p(id, scope)
  ON p.id = d.provider_id AND p.scope = d.provider_scope
WHERE d.profile = sqlc.arg(profile);
