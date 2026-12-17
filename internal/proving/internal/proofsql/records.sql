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

-- name: FenceDataset :one
WITH locked AS MATERIALIZED (
    SELECT generation, lease_until FROM proof_dataset_work WHERE dataset_id = sqlc.arg(dataset_id) FOR NO KEY UPDATE
)
SELECT (generation = sqlc.arg(generation)::bigint AND lease_until > clock_timestamp())::boolean AS current_lease FROM locked;

-- name: FinishDataset :execrows
UPDATE proof_dataset_work SET lease_until = NULL,
    due_at = least(due_at, CASE WHEN sqlc.arg(delay_us)::bigint >= 0
        THEN clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond') END)
WHERE dataset_id = sqlc.arg(dataset_id);

-- name: WakeDataset :execrows
UPDATE proof_dataset_work SET due_at = least(due_at, clock_timestamp()) WHERE dataset_id = $1;

-- name: HasOutstandingAction :one
-- Pending requests and stale receipts block new work, including older
-- requests reopened after a fork. Keep the tx_proof_unresolved predicate
-- and range key: pending sorts at 0, before any valid branch. Receipts are
-- stamped under the branch fence, and the branch only increases, so a
-- validated branch can be stale only if it is less than the current branch.
SELECT EXISTS (
    SELECT 1 FROM chain_networks b JOIN tx_requests t ON t.chain_id = b.chain_id
    WHERE b.chain_id = sqlc.arg(chain_id)::bigint AND t.wake_key = sqlc.arg(dataset_id)::uuid
      AND t.caller_module = 'proving' AND t.state <> 'stopped'
      AND NOT t.receipt_finalized
      AND (CASE WHEN t.receipt_block_hash IS NULL THEN 0 ELSE t.validated_branch END) < b.branch
      AND t.id IS DISTINCT FROM sqlc.narg(new_action_id)::uuid
)::boolean;

-- name: GetAction :one
SELECT expected, dataset_id, verifier_dataset_id,
       creation_block_number, creation_block_hash, creation_tx_hash
FROM proof_actions
WHERE id = sqlc.arg(id);

-- name: InsertAction :one
INSERT INTO proof_actions (id, dataset_id, chain_id, expected, is_proof, verifier_dataset_id,
                           creation_block_number, creation_block_hash, creation_tx_hash)
VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8) RETURNING id;

-- name: LatestApplicableProofs :many
SELECT proof.verifier_dataset_id, proof.tx_hash
FROM proof_dataset_work w
JOIN client_dataset_creations c ON c.id = w.dataset_id AND c.chain_id = w.chain_id
JOIN LATERAL (
    SELECT a.verifier_dataset_id, mined.signed_hash AS tx_hash
    FROM proof_actions a
    JOIN tx_request_evidence t ON t.id = a.id
    JOIN tx_attempts mined ON mined.request_id = t.id AND mined.attempt_number = 1
    WHERE a.dataset_id = w.dataset_id AND a.is_proof
      AND t.state = 'confirmed' AND t.receipt_applies
      -- Match the original creation, not another inclusion using the same numeric dataset ID.
      AND a.verifier_dataset_id = c.dataset_id AND a.creation_block_number = c.creation_block
      AND a.creation_block_hash = c.creation_hash AND a.creation_tx_hash = c.creation_tx
    ORDER BY a.created_at DESC, a.id LIMIT 1
) AS proof ON true
WHERE w.chain_id = sqlc.arg(chain_id) ORDER BY w.dataset_id LIMIT 128;
