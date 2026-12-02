-- name: RegisterDataset :exec
INSERT INTO proof_dataset_work (dataset_id, chain_id) VALUES ($1, $2)
ON CONFLICT (dataset_id) DO NOTHING;

-- name: ClaimDataset :one
WITH due AS (
    SELECT w.dataset_id FROM proof_dataset_work w
    WHERE w.chain_id = sqlc.arg(chain_id) AND w.claim_at <= statement_timestamp()
    ORDER BY w.claim_at, w.dataset_id LIMIT 1 FOR UPDATE SKIP LOCKED
)
UPDATE proof_dataset_work AS w SET generation = w.generation + 1,
    lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond'),
    due_at = CASE WHEN w.due_at > statement_timestamp() THEN w.due_at END
FROM due WHERE w.dataset_id = due.dataset_id RETURNING w.dataset_id, w.generation;

-- name: LockDataset :one
SELECT id FROM client_datasets WHERE id = $1 FOR NO KEY UPDATE;

-- name: FenceDataset :one
WITH locked AS MATERIALIZED (
    SELECT generation, lease_until FROM proof_dataset_work WHERE dataset_id = sqlc.arg(dataset_id) FOR NO KEY UPDATE
)
SELECT (generation = sqlc.arg(generation)::bigint AND lease_until > clock_timestamp())::boolean AS current_lease FROM locked;

-- name: FinishDataset :exec
UPDATE proof_dataset_work SET lease_until = NULL,
    due_at = least(due_at, CASE WHEN sqlc.arg(delay_us)::bigint >= 0
        THEN clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond') END)
WHERE dataset_id = sqlc.arg(dataset_id);

-- name: WakeDataset :execrows
UPDATE proof_dataset_work SET due_at = least(due_at, clock_timestamp()) WHERE dataset_id = $1;

-- name: LockAction :one
SELECT id FROM proof_actions WHERE id = $1 AND dataset_id = $2 FOR NO KEY UPDATE;

-- name: HasOutstandingAction :one
SELECT EXISTS (SELECT 1 FROM proof_actions WHERE dataset_id = $1 AND awaiting_outcome)::boolean;

-- name: GetAction :one
SELECT a.semantic_key, a.expected, a.dataset_id, a.verifier_dataset_id, a.creation_inclusion_revision,
       a.creation_block_number, a.creation_block_hash, a.creation_tx_hash
FROM proof_actions a JOIN tx_requests t ON t.id = a.id
WHERE a.id = sqlc.arg(id) AND t.caller_scope = sqlc.arg(scope);

-- name: InsertAction :one
INSERT INTO proof_actions (id, dataset_id, chain_id, semantic_key, expected, is_proof, verifier_dataset_id,
                           creation_inclusion_revision, creation_block_number, creation_block_hash, creation_tx_hash)
VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id;

-- name: ApplyOutcome :exec
UPDATE proof_actions SET
    resolved_at = CASE WHEN sqlc.arg(resolved)::boolean THEN coalesce(resolved_at, clock_timestamp()) ELSE resolved_at END,
    awaiting_outcome = NOT sqlc.arg(resolved)::boolean,
    applied_revision = sqlc.arg(revision)::bigint
WHERE id = sqlc.arg(id);

-- name: LatestApplicableProofs :many
SELECT proof.verifier_dataset_id, proof.tx_hash
FROM proof_dataset_work w
JOIN client_dataset_creations c ON c.id = w.dataset_id AND c.chain_id = w.chain_id
JOIN LATERAL (
    SELECT a.verifier_dataset_id, mined.signed_hash AS tx_hash
    FROM proof_actions a
    JOIN tx_requests t ON t.id = a.id AND t.outcome_revision = a.applied_revision
    JOIN chain_reconciliation_basis b ON b.chain_id = t.chain_id AND b.branch = t.validated_branch
    JOIN tx_receipts r ON r.request_id = t.id AND r.block_hash = t.receipt_block_hash
    JOIN tx_attempts mined ON mined.request_id = r.request_id AND mined.attempt_number = r.attempt_number
    WHERE a.dataset_id = w.dataset_id AND a.is_proof AND t.caller_scope = sqlc.arg(scope)
      AND r.success AND t.state <> 'canceled'
      -- Match the original creation, even when Client has applied a new inclusion revision for it.
      AND a.verifier_dataset_id = c.dataset_id AND a.creation_block_number = c.creation_block
      AND a.creation_block_hash = c.creation_hash AND a.creation_tx_hash = c.creation_tx
    ORDER BY a.created_at DESC, a.id LIMIT 1
) AS proof ON true
WHERE w.chain_id = sqlc.arg(chain_id) ORDER BY w.dataset_id LIMIT 128;
