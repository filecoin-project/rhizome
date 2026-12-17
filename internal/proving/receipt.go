package proving

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// Receipt returns canonical inclusion of the exact signed attempt. Success
// denotes the intended effect; execution on a different creation or period
// consumes the nonce but is not evidence for the saved action.
func (a *Adapter) Receipt(ctx context.Context, attempt evm.Signed, chainID int64, nonce uint64, action *Action, incarnation clientservice.DatasetIncarnation) (*evm.Inclusion, error) {
	call := action.Call()
	receipt, err := attempt.ReadReceipt(ctx, a.client, chainID, a.cfg.Sender, a.cfg.Verifier, nonce, call.Data, call.Value)
	if err != nil || receipt == nil {
		return nil, err
	}
	dataset := action.Dataset()
	out := &evm.Inclusion{BlockHash: receipt.BlockHash, BlockNumber: receipt.BlockNumber, DataSetID: &dataset}
	if !receipt.Success {
		return out, nil
	}
	applies, err := a.creationApplies(ctx, receipt.View, incarnation)
	if err != nil {
		return nil, err
	}
	if applies {
		if action.Kind() == Prove {
			out.Success, err = a.proofEffect(ctx, receipt.View, action.state, call.Value, receipt.Logs)
		} else {
			out.Success, err = a.transitionEffect(ctx, receipt.View, action.state, receipt.Logs)
		}
		if err != nil {
			return nil, err
		}
	}
	ok, err := receipt.Canonical(ctx, a.client)
	if err != nil || !ok {
		return nil, err
	}
	return out, nil
}

// Cancellation prepares an inert same-nonce replacement against a fresh
// canonical view. This call has no state effect whether it succeeds or reverts.
func (a *Adapter) Cancellation(ctx context.Context, dataset uint64) ([]byte, uint64, error) {
	data, err := cancellationData(dataset)
	if err != nil {
		return nil, 0, err
	}
	view, err := a.latest(ctx)
	if err != nil {
		return nil, 0, err
	}
	selector := rpc.BlockNumberOrHashWithHash(view.BlockHash, true)
	gas, err := a.estimate(ctx, call{From: a.cfg.Sender, To: a.cfg.Verifier, Data: data}, selector)
	if err != nil && dataSetNotLive(err) {
		// getDataSetLeafCount rejects with this selector before doing any
		// work beyond its liveness check. A revert consumes the replacement
		// nonce as well; eth_estimateGas cannot estimate reverting calls.
		return data, 100_000_000, nil
	}
	return data, gas, err
}

func dataSetNotLive(err error) bool {
	var rpcErr rpc.Error
	var dataErr rpc.DataError
	if !errors.As(err, &rpcErr) || rpcErr.ErrorCode() != 3 || !errors.As(err, &dataErr) {
		return false
	}
	selector := contractevents.PDPVerifierDataSetNotLiveErrorID()
	return dataErr.ErrorData() == hexutil.Encode(selector[:4])
}

func cancellationData(dataset uint64) ([]byte, error) {
	if dataset == 0 {
		return nil, errors.New("a verifier dataset ID is required")
	}
	return pdp.PackGetDataSetLeafCount(uintArg(dataset)), nil
}

// ReceiptCancellation treats both statuses as canonical nonce consumption.
func (a *Adapter) ReceiptCancellation(ctx context.Context, attempt evm.Signed, chainID int64, nonce, dataset uint64) (*evm.Inclusion, error) {
	data, err := cancellationData(dataset)
	if err != nil {
		return nil, err
	}
	receipt, err := attempt.ReadReceipt(ctx, a.client, chainID, a.cfg.Sender, a.cfg.Verifier, nonce, data, uint256.Int{})
	if err != nil || receipt == nil {
		return nil, err
	}
	if len(receipt.Logs) != 0 {
		return nil, errors.New("inert cancellation emitted logs")
	}
	return &evm.Inclusion{BlockHash: receipt.BlockHash, BlockNumber: receipt.BlockNumber, DataSetID: &dataset, Success: receipt.Success}, nil
}

func (a *Adapter) proofEffect(ctx context.Context, view evm.View, e expected, value uint256.Int, logs []*types.Log) (bool, error) {
	set := uintArg(e.Dataset)
	var paid, proven bool
	match := true
	for _, log := range logs {
		if log.Address != a.cfg.Verifier || len(log.Topics) == 0 {
			continue
		}
		switch log.Topics[0] {
		case contractevents.PDPProofFeePaid.ID:
			event, err := contractevents.PDPProofFeePaid.Decode(log)
			if err != nil || paid || event.SetId.Cmp(set) != 0 {
				return false, errors.New("invalid proof fee event")
			}
			if fee, ok := uint256.FromBig(event.Fee); !ok || fee.Cmp(value) > 0 {
				return false, errors.New("invalid proof fee event amount")
			}
			paid = true
		case contractevents.PDPPossessionProven.ID:
			event, err := contractevents.PDPPossessionProven.Decode(log)
			if err != nil {
				return false, fmt.Errorf("decode possession proven event: %w", err)
			}
			if !paid || proven || event.SetId.Cmp(set) != 0 {
				return false, errors.New("unexpected possession proven event")
			}
			if len(event.Challenges) != len(e.Targets) {
				return false, errors.New("proof receipt has the wrong challenge count")
			}
			for i, pos := range event.Challenges {
				t := e.Targets[i]
				match = match && pos.PieceId.IsUint64() && pos.Offset.IsUint64() && pos.PieceId.Uint64() == t.Piece && pos.Offset.Uint64() == t.Leaf
			}
			proven = true
		}
	}
	if !proven {
		return false, errors.New("missing possession proven event")
	}
	s := e.Schedule
	if !match || view.BlockNumber < max(s.Challenge, s.Deadline-s.Window) || view.BlockNumber > s.Deadline {
		return false, nil
	}
	listener, err := a.listenerView(ctx, view)
	if err != nil {
		return false, err
	}
	id := uintArg(e.Dataset)
	period := (s.Deadline-s.Activation)/s.Period - 1
	var activation, challenge, challengeRange, seed *big.Int
	var provenPeriod bool
	reads := []readRequest{
		readInto(listener, fwssView.PackProvingActivationEpoch(id), fwssView.UnpackProvingActivationEpoch, &activation),
		readInto(listener, fwssView.PackProvenPeriods(id, uintArg(period)), fwssView.UnpackProvenPeriods, &provenPeriod),
		readInto(a.cfg.Verifier, pdp.PackGetNextChallengeEpoch(id), pdp.UnpackGetNextChallengeEpoch, &challenge),
		readInto(a.cfg.Verifier, pdp.PackGetChallengeRange(id), pdp.UnpackGetChallengeRange, &challengeRange),
		readInto(a.cfg.Verifier, pdp.PackGetRandomness(uintArg(s.Challenge)), pdp.UnpackGetRandomness, &seed),
	}
	reads, cids, byPiece := a.pieceReads(reads, id, e.Targets)
	if err := a.readAll(ctx, view, reads); err != nil {
		return false, err
	}
	if activation.Cmp(uintArg(s.Activation)) != 0 || !provenPeriod || challenge.Cmp(uintArg(s.Challenge)) != 0 ||
		challengeRange.Cmp(uintArg(s.Range)) != 0 || common.BigToHash(seed) != e.Seed {
		return false, nil
	}
	for _, t := range e.Targets {
		if crypto.Keccak256Hash(cids[byPiece[t.Piece]].Data) != t.CID {
			return false, nil
		}
	}
	return true, nil
}

func (a *Adapter) transitionEffect(ctx context.Context, view evm.View, e expected, logs []*types.Log) (bool, error) {
	id := uintArg(e.Dataset)
	var found, nonempty, faulted bool
	var faults, faultDeadline uint64
	for _, log := range logs {
		if len(log.Topics) == 0 {
			continue
		}
		switch {
		case log.Address == a.cfg.FWSS && log.Topics[0] == contractevents.FWSSFaultRecord.ID:
			event, err := contractevents.FWSSFaultRecord.Decode(log)
			if err != nil || faulted || event.DataSetId.Cmp(id) != 0 || !event.PeriodsFaulted.IsUint64() || !event.Deadline.IsUint64() {
				return false, errors.New("invalid proving fault event")
			}
			faults, faultDeadline = event.PeriodsFaulted.Uint64(), event.Deadline.Uint64()
			faulted = true
		case log.Address == a.cfg.Verifier && log.Topics[0] == contractevents.PDPNextProvingPeriod.ID:
			event, err := contractevents.PDPNextProvingPeriod.Decode(log)
			if err != nil || found || event.SetId.Cmp(id) != 0 || event.ChallengeEpoch.Cmp(uintArg(e.NextChallenge)) != 0 {
				return false, errors.New("next proving period event differs from the saved call")
			}
			nonempty = event.LeafCount.Sign() != 0
			found = true
		}
	}
	if !found {
		return false, errors.New("missing next proving period event")
	}
	if !nonempty {
		return false, nil // The exact call closed a dataset emptied before inclusion.
	}
	deadline := e.Schedule.deadlineAt(view.BlockNumber)
	if e.NextDeadline != 0 && e.NextDeadline != deadline {
		return false, nil
	}
	var expectedFaults uint64
	if e.Schedule.Deadline != 0 {
		expectedFaults = (deadline-e.Schedule.Deadline)/e.Schedule.Period - 1
		if !e.WasProven {
			expectedFaults++
		}
	}
	if faults != expectedFaults || faulted && faultDeadline != e.Schedule.Deadline {
		return false, nil
	}
	activation := e.Schedule.Activation
	if activation == 0 {
		activation = view.BlockNumber
	}
	listener, err := a.listenerView(ctx, view)
	if err != nil {
		return false, err
	}
	var observedActivation, observedDeadline, observedChallenge *big.Int
	reads := []readRequest{
		readInto(listener, fwssView.PackProvingActivationEpoch(id), fwssView.UnpackProvingActivationEpoch, &observedActivation),
		readInto(listener, fwssView.PackProvingDeadline(id), fwssView.UnpackProvingDeadline, &observedDeadline),
		readInto(a.cfg.Verifier, pdp.PackGetNextChallengeEpoch(id), pdp.UnpackGetNextChallengeEpoch, &observedChallenge),
	}
	if err := a.readAll(ctx, view, reads); err != nil {
		return false, err
	}
	return observedActivation.Cmp(uintArg(activation)) == 0 && observedDeadline.Cmp(uintArg(deadline)) == 0 &&
		observedChallenge.Cmp(uintArg(e.NextChallenge)) == 0, nil
}
