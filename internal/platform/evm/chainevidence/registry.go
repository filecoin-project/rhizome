package chainevidence

import (
	"context"
	"errors"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5"
)

// Deployment names the immutable network and contract scope of an operation.
type Deployment struct {
	ChainID                     string
	Verifier, FilecoinPay, FWSS common.Address
}

// InstallDeployment is called only by explicit database provisioning. The
// chain ID cannot be rebound to a different network contract.
func InstallDeployment(ctx context.Context, tx pgx.Tx, d Deployment) error {
	if _, err := tx.Exec(ctx, `INSERT INTO chain_networks (chain_id, verifier, filecoin_pay)
		VALUES ($1::text::bigint, $2, $3) ON CONFLICT DO NOTHING`, d.ChainID,
		addressKey(d.Verifier), addressKey(d.FilecoinPay)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chain_deployments (chain_id, fwss) VALUES ($1::text::bigint, $2)
		ON CONFLICT DO NOTHING`, d.ChainID, addressKey(d.FWSS)); err != nil {
		return err
	}
	return VerifyDeployment(ctx, tx, d)
}

type deploymentReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func VerifyDeployment(ctx context.Context, q deploymentReader, d Deployment) error {
	var match bool
	err := q.QueryRow(ctx, `SELECT n.verifier = $3 AND n.filecoin_pay = $4
		FROM chain_networks n JOIN chain_deployments d USING (chain_id)
		WHERE n.chain_id = $1::text::bigint AND d.fwss = $2`, d.ChainID, addressKey(d.FWSS),
		addressKey(d.Verifier), addressKey(d.FilecoinPay)).Scan(&match)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !match {
		return errors.New("configured deployment does not match the database network identity")
	}
	return err
}

func addressKey(addr common.Address) string { return strings.ToLower(addr.Hex()) }
