-- name: ClaimDue :one
WITH due AS (
    SELECT id FROM admissions
    WHERE format = 1 AND claim_at <= statement_timestamp()
    ORDER BY claim_at, created_at, id LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE admissions AS a SET generation = a.generation + 1,
    lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond'),
    due_at = CASE WHEN a.due_at > statement_timestamp() THEN a.due_at END
FROM due WHERE a.id = due.id
RETURNING a.id, a.generation, a.sender_nonce;

-- name: ReadClaimedTransaction :one
SELECT a.chain_id::text AS chain_id, a.sender, a.target, a.value::text AS value,
       a.gas_limit, a.calldata, a.state, a.signed_hash, a.signed_bytes, r.block_hash, r.block_number
FROM admissions AS a
LEFT JOIN receipts AS r ON r.admission_id = a.id AND r.block_hash = a.receipt_block_hash
WHERE a.id = $1;

-- name: OldestDue :one
SELECT claim_at, statement_timestamp()::timestamptz AS now FROM admissions
WHERE format = 1 AND receipt_block_hash IS NULL AND claim_at <= statement_timestamp()
ORDER BY claim_at LIMIT 1;

-- name: AssignSenderNonce :exec
UPDATE admissions SET sender_nonce = sqlc.arg(nonce)::numeric WHERE id = sqlc.arg(id);

-- name: SignedMatches :one
SELECT (signed_hash = sqlc.arg(hash)::text AND signed_bytes = sqlc.arg(raw)::bytea)::boolean AS matches
FROM admissions WHERE id = sqlc.arg(id);

-- name: SaveSigned :exec
UPDATE admissions SET signed_hash = sqlc.arg(hash)::text, signed_bytes = sqlc.arg(raw), state = 'signed'
WHERE id = sqlc.arg(id);

-- name: Renew :exec
UPDATE admissions SET lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond')
WHERE id = sqlc.arg(id);

-- name: MarkSubmitted :exec
UPDATE admissions SET state = 'submitted', lease_until = NULL,
    due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: InsertReceipt :execrows
INSERT INTO receipts (admission_id, block_hash, block_number, success, dataset_id, piece_ids, raw)
VALUES (sqlc.arg(admission_id), sqlc.arg(block_hash), sqlc.arg(block_number)::numeric,
        sqlc.arg(success), nullif(sqlc.arg(dataset_id)::text, '')::numeric, sqlc.arg(piece_ids), sqlc.narg(raw))
ON CONFLICT (admission_id, block_hash) DO NOTHING;

-- name: ReceiptMatches :one
SELECT (block_number = sqlc.arg(block_number)::numeric AND success = sqlc.arg(success)::boolean
    AND dataset_id IS NOT DISTINCT FROM nullif(sqlc.arg(dataset_id)::text, '')::numeric
    AND piece_ids = sqlc.arg(piece_ids)::text[])::boolean AS matches
FROM receipts WHERE admission_id = sqlc.arg(admission_id) AND block_hash = sqlc.arg(block_hash);

-- name: ApplyReceipt :exec
UPDATE admissions SET state = sqlc.arg(state), receipt_block_hash = sqlc.arg(block_hash)::text,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: ClearReceipt :exec
UPDATE admissions SET state = 'submitted', receipt_block_hash = NULL,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: Finish :exec
UPDATE admissions SET lease_until = NULL,
    due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: AdmissionSender :one
SELECT chain_id::text, sender FROM admissions WHERE id = $1;

-- name: LockClaim :one
WITH locked AS MATERIALIZED (
    SELECT sender_nonce, signed_hash, receipt_block_hash,
        entry_count, dataset_id, generation, lease_until
    FROM admissions WHERE id = sqlc.arg(id) FOR UPDATE
)
SELECT sender_nonce, signed_hash, receipt_block_hash,
    entry_count, coalesce(dataset_id::text, '')::text AS dataset_id
FROM locked WHERE generation = sqlc.arg(generation)::bigint AND lease_until > clock_timestamp();
