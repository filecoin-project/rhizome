-- name: InsertChainNetwork :exec
INSERT INTO chain_networks (chain_id, fwss, verifier, filecoin_pay)
VALUES ($1, $2, $3, $4)
ON CONFLICT (chain_id) DO NOTHING;

-- name: MatchDeployment :one
SELECT chain_id FROM chain_networks
WHERE chain_id = sqlc.arg(chain_id) AND fwss = sqlc.arg(fwss)
    AND verifier = sqlc.arg(verifier) AND filecoin_pay = sqlc.arg(filecoin_pay);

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
