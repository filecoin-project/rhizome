-- name: ClaimDue :one
WITH due AS (
    SELECT a.id FROM tx_requests a JOIN chain_reconciliation_basis b ON b.chain_id = a.chain_id
    WHERE a.format = 1
      AND (a.claim_at <= statement_timestamp()
           OR (a.lease_until IS NULL AND a.receipt_block_hash IS NOT NULL AND a.validated_branch < b.branch))
      AND (sqlc.arg(scope_chain)::text = '' OR
           a.chain_id = nullif(sqlc.arg(scope_chain)::text, '')::bigint AND a.sender = sqlc.arg(scope_sender)::text
           AND a.target = sqlc.arg(scope_target)::text
           AND ((a.caller_module = 'proving' AND a.caller_scope = sqlc.arg(proof_scope)::text)
                OR (a.caller_module = 'client' AND EXISTS (
                    SELECT 1 FROM client_admissions c
                    WHERE c.transaction_request_id = a.id AND c.chain_id = a.chain_id
                      AND c.fwss = sqlc.arg(scope_fwss)::text))))
    ORDER BY (a.receipt_block_hash IS NOT NULL AND a.validated_branch < b.branch) DESC,
             a.claim_at, a.created_at, a.id LIMIT 1 FOR UPDATE OF a SKIP LOCKED
)
UPDATE tx_requests AS a SET generation = a.generation + 1,
    lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond'),
    due_at = CASE WHEN a.due_at > statement_timestamp() THEN a.due_at END
FROM due WHERE a.id = due.id
RETURNING a.id, a.generation, a.sender_nonce;

-- name: ReadRequest :one
SELECT a.id, a.caller_module, a.caller_operation_id, a.chain_id::text AS chain_id, a.sender, a.target, a.value::text AS value,
       a.gas_limit, a.calldata, a.state, a.outcome_revision, a.inclusion_revision, a.validated_branch,
       b.branch, s.signed_hash, s.signed_bytes, coalesce(s.issued, false)::boolean AS issued,
       replacement.signed_hash AS replacement_hash, replacement.signed_bytes AS replacement_bytes,
       mined.signed_hash AS receipt_tx_hash,
       r.block_hash, r.block_number, r.success, coalesce(r.dataset_id::text, '')::text AS dataset_id, r.piece_ids, r.raw
FROM tx_requests a
JOIN chain_reconciliation_basis b ON b.chain_id = a.chain_id
LEFT JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
LEFT JOIN tx_attempts replacement ON replacement.request_id = a.id AND replacement.attempt_number = 2
LEFT JOIN tx_receipts r ON r.request_id = a.id AND r.block_hash = a.receipt_block_hash
LEFT JOIN tx_attempts mined ON mined.request_id = r.request_id AND mined.attempt_number = r.attempt_number
WHERE a.id = $1;

-- name: FindRequestByHash :one
SELECT a.id
FROM tx_attempts s JOIN tx_requests a ON a.id = s.request_id
WHERE s.signed_hash = sqlc.arg(hash)::text AND
    (sqlc.arg(chain_id)::text = '' OR s.chain_id = nullif(sqlc.arg(chain_id)::text, '')::bigint)
ORDER BY s.chain_id LIMIT 1;

-- name: FirstHash :one
SELECT coalesce(s.signed_hash, '')::text AS hash FROM tx_requests a
LEFT JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
WHERE a.id = $1;

-- name: OldestDue :one
SELECT claim_at, statement_timestamp()::timestamptz AS now FROM tx_requests
WHERE format = 1 AND receipt_block_hash IS NULL AND claim_at <= statement_timestamp()
ORDER BY claim_at LIMIT 1;

-- name: AssignSenderNonce :exec
UPDATE tx_requests SET sender_nonce = sqlc.arg(nonce)::numeric WHERE id = sqlc.arg(id);

-- name: SignedMatches :one
SELECT (signed_hash = sqlc.arg(hash)::text AND signed_bytes = sqlc.arg(raw)::bytea)::boolean AS matches
FROM tx_attempts WHERE request_id = sqlc.arg(id) AND attempt_number = 1;

-- name: SaveSigned :exec
WITH signed AS (
    UPDATE tx_requests SET state = 'signed' WHERE id = sqlc.arg(id) RETURNING id, chain_id
)
INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes)
SELECT id, 1, chain_id, sqlc.arg(hash)::text, sqlc.arg(raw)::bytea FROM signed;

-- name: CurrentBasis :one
SELECT branch FROM chain_reconciliation_basis WHERE chain_id = sqlc.arg(chain_id)::text::bigint;

-- name: SaveCancellation :exec
INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes, issued)
SELECT id, 2, chain_id, sqlc.arg(hash)::text, sqlc.arg(raw)::bytea, true
FROM tx_requests WHERE id = sqlc.arg(id);

-- name: ReceiptAttempt :one
SELECT attempt_number FROM tx_attempts WHERE request_id = sqlc.arg(id)
    AND (signed_hash = sqlc.arg(hash)::text OR (sqlc.arg(hash)::text = '' AND attempt_number = 1));

-- name: MarkAttemptIssued :exec
UPDATE tx_attempts SET issued = true
WHERE request_id = sqlc.arg(id) AND attempt_number = sqlc.arg(attempt_number) AND NOT issued;

-- name: EarlierUnsettled :one
-- Held under the chain basis and sender lane. Reservations are strictly
-- sequential, but a fork can reopen a consumed nonce ahead of the live holder.
SELECT EXISTS (
    SELECT 1 FROM tx_requests prior JOIN tx_requests current
      ON prior.chain_id = current.chain_id AND prior.sender = current.sender
    WHERE current.id = sqlc.arg(id)
      AND prior.id <> current.id
      AND prior.sender_nonce < coalesce(current.sender_nonce, 18446744073709551615::numeric)
      AND (prior.receipt_block_hash IS NULL OR prior.validated_branch < sqlc.arg(branch)::bigint)
)::boolean;

-- name: StopBeforeIssue :exec
UPDATE tx_requests SET state = 'stopped', sender_nonce = NULL,
    outcome_revision = outcome_revision + 1, lease_until = NULL, due_at = NULL
WHERE id = $1;

-- name: Renew :exec
UPDATE tx_requests SET lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond')
WHERE id = sqlc.arg(id);

-- name: MarkSubmitted :exec
UPDATE tx_requests SET state = 'submitted', lease_until = NULL,
    due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: InsertReceipt :execrows
INSERT INTO tx_receipts (request_id, attempt_number, block_hash, block_number, success, dataset_id, piece_ids, raw)
VALUES (sqlc.arg(request_id), sqlc.arg(attempt_number), sqlc.arg(block_hash), sqlc.arg(block_number)::numeric,
        sqlc.arg(success), nullif(sqlc.arg(dataset_id)::text, '')::numeric, sqlc.arg(piece_ids), sqlc.narg(raw))
ON CONFLICT (request_id, block_hash) DO NOTHING;

-- name: ReceiptMatches :one
SELECT (attempt_number = sqlc.arg(attempt_number) AND block_number = sqlc.arg(block_number)::numeric AND success = sqlc.arg(success)::boolean
    AND dataset_id IS NOT DISTINCT FROM nullif(sqlc.arg(dataset_id)::text, '')::numeric
    AND piece_ids = sqlc.arg(piece_ids)::text[])::boolean AS matches
FROM tx_receipts WHERE request_id = sqlc.arg(request_id) AND block_hash = sqlc.arg(block_hash);

-- name: ApplyReceipt :exec
UPDATE tx_requests SET state = sqlc.arg(state), receipt_block_hash = sqlc.arg(block_hash)::text,
    outcome_revision = outcome_revision + (receipt_block_hash IS DISTINCT FROM sqlc.arg(block_hash)::text)::integer,
    inclusion_revision = CASE WHEN sqlc.arg(state)::text = 'confirmed'
        THEN CASE WHEN receipt_block_hash IS NOT DISTINCT FROM sqlc.arg(block_hash)::text
            THEN inclusion_revision ELSE outcome_revision + 1 END END,
    validated_branch = sqlc.arg(branch)::bigint,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: ClearReceipt :exec
UPDATE tx_requests SET state = 'submitted', receipt_block_hash = NULL, inclusion_revision = NULL,
    outcome_revision = outcome_revision + 1, validated_branch = NULL,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: ValidateReceiptBranch :exec
UPDATE tx_requests SET validated_branch = sqlc.arg(branch)::bigint,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: Finish :exec
UPDATE tx_requests SET lease_until = NULL,
    due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: RequestSender :one
SELECT chain_id::text, sender FROM tx_requests WHERE id = $1;

-- name: LockClaim :one
WITH locked AS MATERIALIZED (
    SELECT id, caller_module, wake_key, sender_nonce, receipt_block_hash, validated_branch,
        expected_entry_count, expected_dataset_id, generation, lease_until
    FROM tx_requests WHERE id = sqlc.arg(id) FOR UPDATE
)
SELECT l.caller_module, l.wake_key, l.sender_nonce, (s.request_id IS NOT NULL)::boolean AS signed,
    coalesce(s.issued, false)::boolean AS issued, (replacement.request_id IS NOT NULL)::boolean AS has_cancellation,
    l.receipt_block_hash, l.validated_branch, l.expected_entry_count,
    coalesce(l.expected_dataset_id::text, '')::text AS dataset_id
FROM locked l LEFT JOIN tx_attempts s ON s.request_id = l.id AND s.attempt_number = 1
LEFT JOIN tx_attempts replacement ON replacement.request_id = l.id AND replacement.attempt_number = 2
WHERE l.generation = sqlc.arg(generation)::bigint AND l.lease_until > clock_timestamp();

-- name: LockOutcomeRequest :one
SELECT id FROM tx_requests WHERE id = $1 FOR SHARE;
