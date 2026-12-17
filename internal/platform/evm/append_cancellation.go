package evm

import (
	"context"
	"math/big"

	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// AppendCancellationData is an inert verifier call at the original sender nonce.
func AppendCancellationData(dataset uint64) []byte {
	return contractevents.PDP.PackGetDataSetLeafCount(new(big.Int).SetUint64(dataset))
}

// AppendCancellation builds a replacement that cannot append to another incarnation.
func (a *Adapter) AppendCancellation(ctx context.Context, dataset uint64) (uint64, error) {
	view, err := a.latestView(ctx)
	if err != nil {
		return 0, err
	}
	gas, err := a.EstimateGasLimit(ctx, AppendCancellationData(dataset), uint256.Int{}, view)
	if err == ErrSimulationRejected || err == ErrDataSetNotLive {
		// The read can revert for a missing dataset; inclusion still consumes the nonce.
		return 100_000_000, nil
	}
	return gas, err
}
