-- name: GetProof :one
SELECT p.key, p.chain_id::text AS chain_id, p.sender, p.target, p.value::text AS value,
    p.gas_limit, p.calldata, p.expected, p.sender_nonce,
    p.signed_hash, p.signed_bytes, p.cancellation_hash, p.cancellation_bytes, p.broadcast, p.canceled,
    r.tx_hash, r.block_hash, r.block_number, coalesce(r.success, false) AS success, r.raw
FROM fulfillment_proofs AS p LEFT JOIN fulfillment_proof_receipts AS r
    ON r.proof_id = p.id AND r.tx_hash = p.receipt_tx_hash AND r.block_hash = p.receipt_block_hash
WHERE p.scope = $1 AND p.key = $2;

-- name: ReservedProof :one
SELECT p.key, p.chain_id::text AS chain_id, p.sender, p.target, p.value::text AS value,
    p.gas_limit, p.calldata, p.expected, p.sender_nonce,
    p.signed_hash, p.signed_bytes, p.cancellation_hash, p.cancellation_bytes, p.broadcast, p.canceled,
    r.tx_hash, r.block_hash, r.block_number, coalesce(r.success, false) AS success, r.raw
FROM fulfillment_proofs AS p LEFT JOIN fulfillment_proof_receipts AS r
    ON r.proof_id = p.id AND r.tx_hash = p.receipt_tx_hash AND r.block_hash = p.receipt_block_hash
WHERE p.scope = sqlc.arg(scope) AND p.id = (
    SELECT l.holder_id FROM senders AS l
    WHERE l.chain_id = sqlc.arg(chain_id)::text::numeric AND l.sender = sqlc.arg(sender) AND l.holder_kind = 'proof'
);

-- name: NextResolvedProof :one
SELECT p.key, p.chain_id::text AS chain_id, p.sender, p.target, p.value::text AS value,
    p.gas_limit, p.calldata, p.expected, p.sender_nonce,
    p.signed_hash, p.signed_bytes, p.cancellation_hash, p.cancellation_bytes, p.broadcast, p.canceled,
    r.tx_hash, r.block_hash, r.block_number, coalesce(r.success, false) AS success, r.raw
FROM fulfillment_proofs AS p LEFT JOIN fulfillment_proof_receipts AS r
    ON r.proof_id = p.id AND r.tx_hash = p.receipt_tx_hash AND r.block_hash = p.receipt_block_hash
WHERE p.scope = sqlc.arg(scope) AND p.key > sqlc.arg(after_key) AND p.receipt_block_hash IS NOT NULL
ORDER BY p.key LIMIT 1;

-- name: EarliestUnresolvedProof :one
SELECT p.key, p.chain_id::text AS chain_id, p.sender, p.target, p.value::text AS value,
    p.gas_limit, p.calldata, p.expected, p.sender_nonce,
    p.signed_hash, p.signed_bytes, p.cancellation_hash, p.cancellation_bytes, p.broadcast, p.canceled,
    r.tx_hash, r.block_hash, r.block_number, coalesce(r.success, false) AS success, r.raw
FROM fulfillment_proofs AS p LEFT JOIN fulfillment_proof_receipts AS r
    ON r.proof_id = p.id AND r.tx_hash = p.receipt_tx_hash AND r.block_hash = p.receipt_block_hash
WHERE p.scope = sqlc.arg(scope) AND p.receipt_block_hash IS NULL AND (
    p.id = (SELECT u.id FROM fulfillment_proofs AS u
        WHERE u.scope = sqlc.arg(scope) AND u.chain_id = sqlc.arg(chain_id)::text::numeric AND u.sender = sqlc.arg(sender)
            AND u.broadcast AND u.receipt_block_hash IS NULL
        ORDER BY u.sender_nonce LIMIT 1)
    OR p.id = (SELECT l.holder_id FROM senders AS l
        WHERE l.chain_id = sqlc.arg(chain_id)::text::numeric AND l.sender = sqlc.arg(sender) AND l.holder_kind = 'proof')
)
ORDER BY p.sender_nonce LIMIT 1;

