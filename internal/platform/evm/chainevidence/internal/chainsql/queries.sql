-- name: InsertChainNetwork :exec
INSERT INTO chain_networks (chain_id, verifier, filecoin_pay)
VALUES ($1, $2, $3)
ON CONFLICT DO NOTHING;

-- name: InsertChainDeployment :exec
INSERT INTO chain_deployments (chain_id, fwss)
VALUES ($1, $2)
ON CONFLICT DO NOTHING;

-- name: DeploymentMatches :one
SELECT n.verifier = sqlc.arg(verifier) AND n.filecoin_pay = sqlc.arg(filecoin_pay) AS matches
FROM chain_networks n JOIN chain_deployments d USING (chain_id)
WHERE n.chain_id = sqlc.arg(chain_id) AND d.fwss = sqlc.arg(fwss);

-- name: EnsureBasis :exec
INSERT INTO chain_reconciliation_basis (chain_id)
VALUES ($1)
ON CONFLICT DO NOTHING;

-- name: ShareBasis :one
SELECT branch FROM chain_reconciliation_basis WHERE chain_id = $1 FOR SHARE;

-- name: LockBasis :one
SELECT branch FROM chain_reconciliation_basis WHERE chain_id = $1 FOR NO KEY UPDATE;

-- name: AdvanceBasis :exec
UPDATE chain_reconciliation_basis SET branch = branch + 1 WHERE chain_id = $1;
