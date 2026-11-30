-- name: InsertProof :execrows
INSERT INTO fulfillment_proofs (scope, key, chain_id, sender, target, value, gas_limit, calldata, expected)
VALUES (sqlc.arg(scope), sqlc.arg(key), sqlc.arg(chain_id)::text::numeric, sqlc.arg(sender), sqlc.arg(target),
    sqlc.arg(value)::text::numeric, sqlc.arg(gas_limit)::numeric, sqlc.arg(calldata), sqlc.arg(expected))
ON CONFLICT (scope, key) DO NOTHING;

-- name: GetProofState :one
SELECT id, chain_id::text AS chain_id, sender, sender_nonce,
    signed_hash, cancellation_hash, receipt_tx_hash, receipt_block_hash, broadcast, canceled
FROM fulfillment_proofs WHERE scope = $1 AND key = $2;

-- name: SetProofNonce :exec
UPDATE fulfillment_proofs SET sender_nonce = sqlc.arg(sender_nonce)::numeric WHERE id = sqlc.arg(id);

-- name: ProofSignedMatches :one
SELECT signed_bytes = sqlc.arg(signed_bytes) AS matches FROM fulfillment_proofs WHERE id = sqlc.arg(id);

-- name: ProofCancellationMatches :one
SELECT cancellation_bytes = sqlc.arg(cancellation_bytes) AS matches FROM fulfillment_proofs WHERE id = sqlc.arg(id);

-- name: SetProofSigned :exec
UPDATE fulfillment_proofs SET signed_hash = sqlc.arg(signed_hash), signed_bytes = sqlc.arg(signed_bytes)
WHERE id = sqlc.arg(id);

-- name: SetProofCancellation :exec
UPDATE fulfillment_proofs SET cancellation_hash = sqlc.arg(cancellation_hash), cancellation_bytes = sqlc.arg(cancellation_bytes)
WHERE id = sqlc.arg(id);

-- name: SetProofBroadcast :exec
UPDATE fulfillment_proofs SET broadcast = true WHERE id = $1;

-- name: InsertProofReceipt :execrows
INSERT INTO fulfillment_proof_receipts (proof_id, tx_hash, block_hash, block_number, success, raw)
VALUES (sqlc.arg(proof_id), sqlc.arg(tx_hash), sqlc.arg(block_hash), sqlc.arg(block_number)::numeric,
    sqlc.arg(success), sqlc.narg(raw))
ON CONFLICT (proof_id, tx_hash, block_hash) DO NOTHING;

-- name: ProofReceiptMatches :one
SELECT (block_number = sqlc.arg(block_number)::numeric AND success = sqlc.arg(success))::boolean AS matches
FROM fulfillment_proof_receipts
WHERE proof_id = sqlc.arg(proof_id) AND tx_hash = sqlc.arg(tx_hash) AND block_hash = sqlc.arg(block_hash);

-- name: SetProofReceipt :exec
UPDATE fulfillment_proofs SET receipt_tx_hash = sqlc.arg(receipt_tx_hash), receipt_block_hash = sqlc.arg(receipt_block_hash)
WHERE id = sqlc.arg(id);

-- name: HasProofReceiptBlock :one
SELECT EXISTS (SELECT 1 FROM fulfillment_proof_receipts WHERE proof_id = $1 AND block_hash = $2);

-- name: ClearProofReceipt :exec
UPDATE fulfillment_proofs SET receipt_tx_hash = NULL, receipt_block_hash = NULL WHERE id = $1;

-- name: SetProofCanceled :exec
UPDATE fulfillment_proofs SET canceled = true WHERE id = $1;
