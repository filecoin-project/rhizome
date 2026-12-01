-- name: RegisterDataset :exec
WITH dataset AS (
    INSERT INTO fulfillment_datasets (scope, chain_id, fwss, dataset)
    VALUES (sqlc.arg(scope), sqlc.arg(chain_id)::text::bigint, sqlc.arg(fwss)::text, sqlc.arg(dataset)::numeric)
    ON CONFLICT (scope, dataset) DO NOTHING RETURNING id, scope
)
INSERT INTO fulfillment_dataset_work (id, scope) SELECT id, scope FROM dataset;

-- name: ClaimDataset :one
WITH due AS (
    SELECT w.id FROM fulfillment_dataset_work w
    WHERE w.scope = sqlc.arg(scope) AND w.claim_at <= statement_timestamp()
    ORDER BY w.claim_at, w.id LIMIT 1 FOR UPDATE SKIP LOCKED
), claimed AS (
    UPDATE fulfillment_dataset_work AS w SET generation = w.generation + 1,
        lease_until = clock_timestamp() + (sqlc.arg(lease_us)::bigint * interval '1 microsecond'),
        due_at = CASE WHEN w.due_at > statement_timestamp() THEN w.due_at END
    FROM due WHERE w.id = due.id RETURNING w.id, w.generation
)
SELECT c.id, c.generation, d.dataset FROM claimed c JOIN fulfillment_datasets d ON d.id = c.id;

-- name: LockDataset :one
SELECT id FROM fulfillment_datasets WHERE id = $1 FOR NO KEY UPDATE;

-- name: FenceDataset :one
WITH locked AS MATERIALIZED (
    SELECT generation, lease_until FROM fulfillment_dataset_work WHERE id = sqlc.arg(id) FOR NO KEY UPDATE
)
SELECT (generation = sqlc.arg(generation)::bigint AND lease_until > clock_timestamp())::boolean AS current_lease FROM locked;

-- name: FinishDataset :exec
UPDATE fulfillment_dataset_work SET lease_until = NULL,
    due_at = least(due_at, CASE WHEN sqlc.arg(delay_us)::bigint >= 0
        THEN clock_timestamp() + (sqlc.arg(delay_us)::bigint * interval '1 microsecond') END)
WHERE id = sqlc.arg(id);

-- name: WakeDataset :execrows
UPDATE fulfillment_dataset_work SET due_at = least(due_at, clock_timestamp()) WHERE id = $1;

-- name: AddOutcomeHint :exec
INSERT INTO fulfillment_outcome_hints (dataset_id, action_id) VALUES ($1, $2) ON CONFLICT DO NOTHING;

-- name: NextOutcomeHint :one
SELECT h.action_id FROM fulfillment_outcome_hints h
JOIN fulfillment_actions a ON a.id = h.action_id AND a.dataset_id = h.dataset_id
WHERE h.dataset_id = $1 ORDER BY a.created_at, h.action_id LIMIT 1 FOR NO KEY UPDATE OF a;

-- name: HasOutcomeHint :one
SELECT EXISTS (SELECT 1 FROM fulfillment_outcome_hints WHERE dataset_id = $1)::boolean;

-- name: RemoveOutcomeHint :exec
DELETE FROM fulfillment_outcome_hints WHERE dataset_id = $1 AND action_id = $2;

-- name: HasOutstandingAction :one
SELECT EXISTS (SELECT 1 FROM fulfillment_actions WHERE dataset_id = $1 AND awaiting_outcome)::boolean;

-- name: GetAction :one
SELECT a.semantic_key, a.expected, d.dataset
FROM fulfillment_actions a JOIN fulfillment_datasets d ON d.id = a.dataset_id
WHERE a.id = sqlc.arg(id) AND d.scope = sqlc.arg(scope);

-- name: InsertAction :one
INSERT INTO fulfillment_actions AS action (id, dataset_id, chain_id, semantic_key, expected, is_proof)
SELECT gen_random_uuid(), dataset.id, dataset.chain_id, sqlc.arg(semantic_key), sqlc.arg(expected), sqlc.arg(is_proof)
FROM fulfillment_datasets AS dataset WHERE dataset.id = sqlc.arg(dataset_id) RETURNING action.id;

-- name: ApplyOutcome :exec
UPDATE fulfillment_actions SET
    resolved_at = CASE WHEN sqlc.arg(resolved)::boolean THEN coalesce(resolved_at, clock_timestamp()) ELSE resolved_at END,
    awaiting_outcome = NOT sqlc.arg(resolved)::boolean,
    applied_revision = sqlc.arg(revision)::bigint, applied_success = sqlc.arg(success)::boolean
WHERE id = sqlc.arg(id);

-- name: LatestAppliedProofs :many
SELECT d.dataset, proof.id, proof.applied_revision FROM fulfillment_datasets d
JOIN LATERAL (
    SELECT a.id, a.applied_revision FROM fulfillment_actions a WHERE a.dataset_id = d.id AND a.is_proof AND a.applied_success
    ORDER BY a.created_at DESC, a.id LIMIT 1
) AS proof ON true
WHERE d.scope = $1 ORDER BY d.dataset LIMIT 128;

-- name: RequiredDeployments :many
SELECT DISTINCT chain_id::text AS chain_id, fwss, scope FROM fulfillment_datasets ORDER BY chain_id, fwss, scope;
