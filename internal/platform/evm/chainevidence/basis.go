package chainevidence

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// EnsureBasis registers the configured chain's shared fork token.
func EnsureBasis(ctx context.Context, tx pgx.Tx, chainID string) error {
	_, err := tx.Exec(ctx, `INSERT INTO chain_reconciliation_basis (chain_id) VALUES ($1::text::numeric) ON CONFLICT DO NOTHING`, chainID)
	return err
}

// ShareBasis locks the observed branch token before a chain-derived domain update.
func ShareBasis(ctx context.Context, tx pgx.Tx, chainID string) (int64, error) {
	var branch int64
	err := tx.QueryRow(ctx, `SELECT branch FROM chain_reconciliation_basis WHERE chain_id = $1::text::numeric FOR SHARE`, chainID).Scan(&branch)
	return branch, err
}

// LockBasis locks the branch token before publishing an observed fork.
func LockBasis(ctx context.Context, tx pgx.Tx, chainID string) (int64, error) {
	var branch int64
	err := tx.QueryRow(ctx, `SELECT branch FROM chain_reconciliation_basis WHERE chain_id = $1::text::numeric FOR NO KEY UPDATE`, chainID).Scan(&branch)
	return branch, err
}

// AdvanceBasis invalidates prior branch observations in a transaction holding
// the token's update lock.
func AdvanceBasis(ctx context.Context, tx pgx.Tx, chainID string) error {
	_, err := tx.Exec(ctx, `UPDATE chain_reconciliation_basis SET branch = branch + 1 WHERE chain_id = $1::text::numeric`, chainID)
	return err
}
