package evm

import (
	"context"
	"errors"

	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

const maxCancellationGas = 1_000_000_000

var cancellationData = contractevents.PDP.PackGetChallengeFinality()

// SignCancellation replaces a saved attempt at the same nonce with an inert verifier call.
func (a *Adapter) SignCancellation(ctx context.Context, original Signed) (Signed, error) {
	tx, err := original.decode()
	if err != nil {
		return Signed{}, err
	}
	if err := checkRoute(tx, a.cfg.ChainID, a.cfg.Sender, a.cfg.Verifier); err != nil {
		return Signed{}, err
	}
	view, err := a.latestView(ctx)
	if err != nil {
		return Signed{}, err
	}
	gas, err := a.EstimateGasLimit(ctx, cancellationData, uint256.Int{}, view)
	if err != nil {
		return Signed{}, err
	}
	if gas > maxCancellationGas {
		return Signed{}, errors.New("verifier cancellation gas exceeds limit")
	}
	return a.signWithFees(ctx, tx.Nonce(), cancellationData, uint256.Int{}, gas, tx)
}

// CancellationReceipt treats either canonical status as nonce consumption.
func (a *Adapter) CancellationReceipt(ctx context.Context, attempt Signed, nonce uint64) (*Inclusion, error) {
	receipt, err := attempt.ReadReceipt(ctx, a.client.Client(), a.cfg.ChainID, a.cfg.Sender, a.cfg.Verifier, nonce, cancellationData, uint256.Int{})
	if err != nil || receipt == nil {
		return nil, err
	}
	if len(receipt.Logs) != 0 {
		return nil, errors.New("inert verifier cancellation emitted logs")
	}
	return &Inclusion{BlockHash: receipt.BlockHash, BlockNumber: receipt.BlockNumber, Success: receipt.Success}, nil
}
