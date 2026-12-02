package chainevidence

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence/internal/chainsql"
	"github.com/jackc/pgx/v5"
)

// Deployment names the immutable network and contract scope of an operation.
type Deployment struct {
	ChainID                     int64
	Verifier, FilecoinPay, FWSS common.Address
}

// InstallDeployment is called only by explicit database provisioning. The
// chain ID cannot be rebound to a different network contract.
func InstallDeployment(ctx context.Context, tx pgx.Tx, d Deployment) error {
	q := chainsql.New(tx)
	if err := q.InsertChainNetwork(ctx, chainsql.InsertChainNetworkParams{
		ChainID: d.ChainID, Verifier: addressKey(d.Verifier), FilecoinPay: addressKey(d.FilecoinPay),
	}); err != nil {
		return err
	}
	if err := q.InsertChainDeployment(ctx, chainsql.InsertChainDeploymentParams{
		ChainID: d.ChainID, Fwss: addressKey(d.FWSS),
	}); err != nil {
		return err
	}
	return VerifyDeployment(ctx, tx, d)
}

func VerifyDeployment(ctx context.Context, db chainsql.DBTX, d Deployment) error {
	match, err := chainsql.New(db).DeploymentMatches(ctx, chainsql.DeploymentMatchesParams{
		ChainID: d.ChainID, Fwss: addressKey(d.FWSS),
		Verifier: addressKey(d.Verifier), FilecoinPay: addressKey(d.FilecoinPay),
	})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !match.Bool {
		return errors.New("configured deployment does not match the database network identity")
	}
	return err
}

func addressKey(addr common.Address) string { return strings.ToLower(addr.Hex()) }
