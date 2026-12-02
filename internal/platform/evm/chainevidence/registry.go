package chainevidence

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence/internal/chainsql"
	"github.com/jackc/pgx/v5"
)

// Deployment is the immutable contract binding for a chain.
type Deployment struct {
	ChainID                     int64
	Verifier, FilecoinPay, FWSS common.Address
}

// InstallDeployment is called only by explicit database provisioning. An
// existing chain must use exactly the same contract binding.
func InstallDeployment(ctx context.Context, tx pgx.Tx, d Deployment) error {
	if err := chainsql.New(tx).InsertChainNetwork(ctx, chainsql.InsertChainNetworkParams{
		ChainID: d.ChainID, Fwss: addressKey(d.FWSS),
		Verifier: addressKey(d.Verifier), FilecoinPay: addressKey(d.FilecoinPay),
	}); err != nil {
		return err
	}
	if err := VerifyDeployment(ctx, tx, d); err != nil {
		return err
	}
	return EnsureBasis(ctx, tx, d.ChainID)
}

func VerifyDeployment(ctx context.Context, db chainsql.DBTX, d Deployment) error {
	_, err := chainsql.New(db).MatchDeployment(ctx, chainsql.MatchDeploymentParams{
		ChainID: d.ChainID, Fwss: addressKey(d.FWSS),
		Verifier: addressKey(d.Verifier), FilecoinPay: addressKey(d.FilecoinPay),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("configured deployment does not match the database chain binding")
	}
	return err
}

func addressKey(addr common.Address) string { return strings.ToLower(addr.Hex()) }
