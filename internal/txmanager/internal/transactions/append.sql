-- name: TrackedCreationOutcome :one
SELECT coalesce(a.receipt_block_hash, '')::text AS block_hash, coalesce(a.receipt_block_number, 0)::uint64 AS block_number,
       (a.state = 'confirmed')::boolean AS success, a.receipt_dataset_id AS dataset_id
FROM tx_requests a
JOIN chain_networks b ON b.chain_id = a.chain_id AND (a.receipt_finalized OR b.branch = a.validated_branch)
WHERE a.id = $1 AND a.caller_module = 'client' AND a.expected_dataset_id IS NULL AND a.receipt_block_hash IS NOT NULL;

-- name: TrackedCreationAttempt :one
SELECT s.signed_hash, a.calldata, a.value
FROM tx_requests a JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
WHERE a.id = $1 AND a.caller_module = 'client' AND a.expected_dataset_id IS NULL;

-- name: TrackedCreationSigned :one
SELECT EXISTS (
    SELECT 1 FROM tx_requests a JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
    JOIN chain_networks n ON n.chain_id = a.chain_id
    JOIN client_admissions c ON (c.id, c.chain_id) = (a.id, a.chain_id) AND c.create_nonce IS NOT NULL
    JOIN client_datasets d ON (d.id, d.chain_id) = (c.client_dataset_ref, c.chain_id)
    WHERE a.id = sqlc.arg(id)::uuid AND a.caller_module = 'client' AND a.expected_dataset_id IS NULL
      AND a.chain_id = sqlc.arg(chain_id)::bigint AND n.fwss = sqlc.arg(fwss)::text
      AND a.wake_key = sqlc.arg(wake_key)::uuid AND d.id = a.wake_key
      AND a.sender = sqlc.arg(sender)::text AND a.target = sqlc.arg(target)::text
      AND d.client_dataset_id = sqlc.arg(client_dataset_id)::"numeric"
      AND d.payer = sqlc.arg(payer)::text AND d.payee = sqlc.arg(payee)::text
)::boolean;
