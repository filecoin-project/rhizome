-- name: ClaimDue :one
WITH due AS (
    SELECT a.id FROM tx_requests a JOIN chain_networks b ON b.chain_id = a.chain_id
    WHERE NOT a.receipt_finalized
      AND (a.claim_at <= statement_timestamp()
           OR (a.lease_until IS NULL AND a.receipt_block_hash IS NOT NULL AND a.validated_branch < b.branch))
      AND a.chain_id = sqlc.arg(scope_chain)::bigint AND a.sender = sqlc.arg(scope_sender)::text
      AND a.target = sqlc.arg(scope_target)::text AND b.fwss = sqlc.arg(scope_fwss)::text
      AND (a.caller_module = 'client' OR sqlc.arg(can_prove)::boolean)
    ORDER BY (a.receipt_block_hash IS NOT NULL AND a.validated_branch < b.branch) DESC,
             a.claim_at, a.created_at, a.id LIMIT 1 FOR UPDATE OF a SKIP LOCKED
)
UPDATE tx_requests AS a SET generation = a.generation + 1,
    lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond'),
    due_at = CASE WHEN a.due_at > statement_timestamp() THEN a.due_at END
FROM due WHERE a.id = due.id
RETURNING a.id, a.generation, a.sender_nonce;

-- name: ReadRequest :one
SELECT a.id, a.caller_module, a.chain_id, a.fwss, a.sender, a.target, a.value,
       a.gas_limit, a.calldata, a.state, a.receipt_applies,
       a.expected_dataset_id, a.append_creation_request_id, a.append_creation_block, a.append_creation_hash,
       (d.id IS NOT NULL)::boolean AS append_dataset_bound,
       coalesce(d.client_dataset_id, 0)::uint256 AS append_client_dataset_id,
       coalesce(d.payer, '')::text AS append_payer, coalesce(d.payee, '')::text AS append_payee,
       a.branch, s.signed_hash, s.signed_bytes,
       replacement.signed_hash AS replacement_hash, replacement.signed_bytes AS replacement_bytes,
       coalesce(CASE WHEN a.state = 'canceled' THEN replacement.signed_hash ELSE s.signed_hash END, '')::text AS receipt_tx_hash,
       a.receipt_block_hash AS block_hash, a.receipt_block_number AS block_number,
       a.receipt_dataset_id AS dataset_id, a.receipt_first_piece_id, a.expected_entry_count
FROM tx_request_evidence a
LEFT JOIN client_admissions c ON (c.id, c.chain_id) = (a.id, a.chain_id)
    AND c.client_dataset_ref = a.wake_key AND c.create_nonce IS NULL
    AND a.append_creation_request_id IS NOT NULL
LEFT JOIN client_datasets d ON (d.id, d.chain_id) = (c.client_dataset_ref, c.chain_id)
LEFT JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
LEFT JOIN tx_attempts replacement ON replacement.request_id = a.id AND replacement.attempt_number = 2
WHERE a.id = $1;

-- name: FindRequestByHash :one
SELECT request_id FROM tx_attempts
WHERE signed_hash = sqlc.arg(hash)::text AND chain_id = sqlc.arg(chain_id)::bigint;

-- name: FirstHash :one
SELECT coalesce(s.signed_hash, '')::text AS hash, (a.state = 'stopped')::boolean AS stopped FROM tx_requests a
LEFT JOIN tx_attempts s ON s.request_id = a.id AND s.attempt_number = 1
WHERE a.id = $1;

-- name: OldestDue :one
SELECT claim_at, statement_timestamp()::timestamptz AS now FROM tx_requests
WHERE receipt_block_hash IS NULL AND claim_at <= statement_timestamp()
ORDER BY claim_at LIMIT 1;

-- name: AssignSenderNonce :execrows
UPDATE tx_requests SET sender_nonce = sqlc.arg(nonce)::numeric WHERE id = sqlc.arg(id);

-- name: InsertAttempt :execrows
INSERT INTO tx_attempts (request_id, attempt_number, chain_id, signed_hash, signed_bytes)
SELECT id, sqlc.arg(attempt_number)::integer, chain_id, sqlc.arg(hash)::text, sqlc.arg(raw)::bytea
FROM tx_requests WHERE id = sqlc.arg(id);

-- name: CurrentBasis :one
SELECT branch FROM chain_networks WHERE chain_id = sqlc.arg(chain_id)::bigint;

-- name: ReceiptAttempt :one
SELECT attempt_number FROM tx_attempts WHERE request_id = sqlc.arg(id) AND signed_hash = sqlc.arg(hash)::text;

-- name: EarlierUnsettled :one
-- Held under the chain basis and sender lock. Every assignable nonce is below
-- uint64 max, so an unassigned request checks all retained assignments.
SELECT EXISTS (
    SELECT 1 FROM tx_requests prior JOIN tx_requests current
      ON prior.chain_id = current.chain_id AND prior.sender = current.sender
    WHERE current.id = sqlc.arg(id)
      AND prior.sender_nonce IS NOT NULL
      AND prior.sender_nonce < coalesce(current.sender_nonce, 18446744073709551615::numeric)
      AND NOT prior.receipt_finalized
      AND (prior.receipt_block_hash IS NULL OR prior.validated_branch < sqlc.arg(branch)::bigint)
)::boolean;

-- name: SenderNonceFloor :one
-- Seek the greatest retained nonce in sender_nonce_assignments.
SELECT coalesce((
    SELECT (
        SELECT prior.sender_nonce + 1 FROM tx_requests prior
        WHERE prior.chain_id = current.chain_id AND prior.sender = current.sender
          AND prior.sender_nonce IS NOT NULL
        ORDER BY prior.sender_nonce DESC LIMIT 1
    ) FROM tx_requests current WHERE current.id = $1
), 0)::uint64;

-- name: StopBeforeIssue :exec
UPDATE tx_requests SET state = 'stopped', sender_nonce = NULL, lease_until = NULL, due_at = NULL
WHERE id = $1;

-- name: Renew :exec
UPDATE tx_requests SET lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond')
WHERE id = sqlc.arg(id);

-- name: ApplyReceipt :execrows
UPDATE tx_requests SET state = sqlc.arg(state), receipt_block_hash = sqlc.arg(block_hash)::text,
    receipt_block_number = sqlc.arg(block_number)::numeric, receipt_dataset_id = sqlc.narg(dataset_id)::numeric,
    receipt_first_piece_id = sqlc.narg(first_piece_id)::numeric, validated_branch = sqlc.arg(branch)::bigint,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id) AND (receipt_block_hash IS NULL OR
    (state, receipt_block_hash, receipt_block_number, receipt_dataset_id, receipt_first_piece_id)
        IS NOT DISTINCT FROM (sqlc.arg(state)::text, sqlc.arg(block_hash)::text, sqlc.arg(block_number)::numeric,
                              sqlc.narg(dataset_id)::numeric, sqlc.narg(first_piece_id)::numeric));

-- name: ClearReceipt :exec
UPDATE tx_requests SET state = 'pending', receipt_block_hash = NULL, receipt_block_number = NULL,
    receipt_dataset_id = NULL, receipt_first_piece_id = NULL, validated_branch = NULL,
    lease_until = NULL, due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: ValidateReceiptBranch :exec
UPDATE tx_requests SET validated_branch = sqlc.arg(branch)::bigint, receipt_finalized = sqlc.arg(finalized)::boolean,
    lease_until = NULL, due_at = CASE WHEN NOT sqlc.arg(finalized)::boolean
        THEN least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond')) END
WHERE id = sqlc.arg(id);

-- name: Finish :exec
UPDATE tx_requests SET lease_until = NULL,
    due_at = least(due_at, clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond'))
WHERE id = sqlc.arg(id);

-- name: EnsureSender :exec
INSERT INTO senders (chain_id, sender)
VALUES (sqlc.arg(chain_id)::bigint, sqlc.arg(sender)::text) ON CONFLICT DO NOTHING;

-- name: LockRequestSender :one
-- Other requests can still reference this sender while its row is locked.
SELECT 1::integer FROM senders s JOIN tx_requests a USING (chain_id, sender)
WHERE a.id = $1 FOR NO KEY UPDATE OF s;

-- name: LockClaim :one
WITH locked AS MATERIALIZED (
    SELECT id, caller_module, wake_key, chain_id, sender_nonce, receipt_block_hash, validated_branch,
        expected_entry_count, expected_dataset_id, generation, lease_until
    FROM tx_requests WHERE id = sqlc.arg(id) FOR UPDATE
)
SELECT l.caller_module, l.wake_key, l.chain_id, l.sender_nonce, (s.request_id IS NOT NULL)::boolean AS signed,
    (replacement.request_id IS NOT NULL)::boolean AS has_cancellation,
    l.receipt_block_hash, l.validated_branch, l.expected_entry_count, l.expected_dataset_id
FROM locked l LEFT JOIN tx_attempts s ON s.request_id = l.id AND s.attempt_number = 1
LEFT JOIN tx_attempts replacement ON replacement.request_id = l.id AND replacement.attempt_number = 2
WHERE l.generation = sqlc.arg(generation)::bigint AND l.lease_until > clock_timestamp();
