-- name: InsertDataset :one
INSERT INTO client_datasets (chain_id, fwss, payer, payee, client_dataset_id, required_profile)
VALUES (sqlc.arg(chain_id)::bigint, sqlc.arg(fwss)::text, sqlc.arg(payer)::text, sqlc.arg(payee)::text,
        sqlc.arg(client_dataset_id)::"numeric", sqlc.arg(required_profile)::text)
ON CONFLICT (chain_id, payer, client_dataset_id) DO NOTHING
RETURNING id;

-- name: LockDatasetForAppend :one
SELECT d.id
FROM client_datasets d
JOIN client_admissions a ON a.client_dataset_ref = d.id AND a.create_nonce IS NOT NULL
WHERE d.chain_id = sqlc.arg(chain_id)::bigint AND d.payer = sqlc.arg(payer)::text
  AND d.client_dataset_id = sqlc.arg(client_dataset_id)::"numeric"
  AND d.fwss = sqlc.arg(fwss)::text AND d.payee = sqlc.arg(payee)::text
  AND d.required_profile = sqlc.arg(required_profile)::text AND a.client = sqlc.arg(client)::text
  AND a.transaction_request_id = sqlc.arg(creation_request_id)::uuid
FOR NO KEY UPDATE OF d;

-- name: ManagedCreation :one
SELECT a.transaction_request_id, d.required_profile
FROM client_datasets d
JOIN client_admissions a ON a.client_dataset_ref = d.id AND a.create_nonce IS NOT NULL
WHERE d.chain_id = sqlc.arg(chain_id)::bigint AND d.payer = sqlc.arg(payer)::text
  AND d.client_dataset_id = sqlc.arg(client_dataset_id)::"numeric"
  AND d.fwss = sqlc.arg(fwss)::text AND a.client = sqlc.arg(client)::text;

-- name: LockDataset :one
SELECT id FROM client_datasets
WHERE id = sqlc.arg(id)::uuid AND chain_id = sqlc.arg(chain_id)::bigint
FOR NO KEY UPDATE;

-- name: CurrentDataset :one
SELECT c.dataset_id::numeric AS dataset_id, c.creation_block::numeric AS creation_block,
       c.creation_hash::text AS creation_hash, c.creation_tx::text AS creation_tx, c.inclusion_revision
FROM client_dataset_creations c
WHERE c.id = sqlc.arg(id)::uuid AND c.chain_id = sqlc.arg(chain_id)::bigint;
