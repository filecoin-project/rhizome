package chainevidence

import (
	"context"

	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence/internal/chainsql"
	"github.com/jackc/pgx/v5"
)

// EnsureBasis registers the configured chain's shared fork token.
func EnsureBasis(ctx context.Context, tx pgx.Tx, chainID int64) error {
	return chainsql.New(tx).EnsureBasis(ctx, chainID)
}

// ShareBasis locks the observed branch token before a chain-derived domain update.
func ShareBasis(ctx context.Context, tx pgx.Tx, chainID int64) (int64, error) {
	return chainsql.New(tx).ShareBasis(ctx, chainID)
}

// LockBasis locks the branch token before publishing an observed fork.
func LockBasis(ctx context.Context, tx pgx.Tx, chainID int64) (int64, error) {
	return chainsql.New(tx).LockBasis(ctx, chainID)
}

// AdvanceBasis invalidates prior branch observations in a transaction holding
// the token's update lock.
func AdvanceBasis(ctx context.Context, tx pgx.Tx, chainID int64) error {
	return chainsql.New(tx).AdvanceBasis(ctx, chainID)
}
