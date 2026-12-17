-- name: PublishedAppendCreation :many
SELECT d.id AS dataset_ref, c.creation_request_id, c.creation_block::numeric AS creation_block,
       c.creation_hash::text AS creation_hash, d.client_dataset_id, d.required_profile
FROM client_dataset_creations c
JOIN client_datasets d ON (d.id, d.chain_id) = (c.id, c.chain_id)
WHERE c.chain_id = sqlc.arg(chain_id)::bigint AND c.dataset_id = sqlc.arg(dataset_id)::uint64
  AND c.sender = sqlc.arg(sender)::text AND c.target = sqlc.arg(target)::text
  AND d.payer = sqlc.arg(payer)::text AND d.payee = sqlc.arg(payee)::text
  AND c.fwss = sqlc.arg(fwss)::text AND c.client = sqlc.arg(client)::text
LIMIT 2;
