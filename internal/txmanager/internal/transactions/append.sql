-- name: TrackedCreationOutcome :one
SELECT r.block_hash, r.block_number, r.success, r.dataset_id
FROM tx_requests a
JOIN chain_reconciliation_basis b ON b.chain_id = a.chain_id AND b.branch = a.validated_branch
JOIN tx_receipts r ON r.request_id = a.id AND r.block_hash = a.receipt_block_hash AND r.attempt_number = 1
WHERE a.id = $1 AND a.caller_module = 'client' AND a.expected_dataset_id IS NULL;

-- name: TrackedCreationAttempt :one
SELECT s.signed_hash, a.calldata, a.value
FROM tx_requests a JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
WHERE a.id = $1 AND a.caller_module = 'client' AND a.expected_dataset_id IS NULL;

-- name: TrackedCreationSigned :one
SELECT EXISTS (
    SELECT 1 FROM tx_requests a JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
    WHERE a.id = sqlc.arg(id)::uuid AND a.caller_module = 'client' AND a.expected_dataset_id IS NULL
      AND a.chain_id = sqlc.arg(chain_id)::bigint AND a.fwss = sqlc.arg(fwss)::text
      AND a.wake_key = sqlc.arg(wake_key)::uuid AND a.sender = sqlc.arg(sender)::text AND a.target = sqlc.arg(target)::text
)::boolean;
