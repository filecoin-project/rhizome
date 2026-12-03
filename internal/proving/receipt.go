package proving

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

// Receipt returns canonical inclusion of the exact signed attempt. Success
// denotes the intended effect; execution on a different creation or period
// consumes the nonce but is not evidence for the saved action. Raw retains the
// original RPC status. Missing or orphaned inclusion remains unresolved.
func (a *Adapter) Receipt(ctx context.Context, hash common.Hash, action *Action, incarnation clientservice.DatasetIncarnation) (*evm.Inclusion, error) {
	call := action.Call()
	return a.receipt(ctx, hash, action.Dataset(), call.Data, call.Value, func(ctx context.Context, view evm.View, logs []*types.Log) (bool, error) {
		applies, err := a.creationApplies(ctx, view, incarnation)
		if err != nil || !applies {
			return false, err
		}
		if action.Kind() == Prove {
			return a.proofEffect(ctx, view, action.state, call.Value, logs)
		}
		return a.transitionEffect(ctx, view, action.state, logs)
	})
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
func (a *Adapter) ReceiptCancellation(ctx context.Context, hash common.Hash, dataset uint64) (*evm.Inclusion, error) {
	data, err := cancellationData(dataset)
	if err != nil {
		return nil, err
	}
	return a.receipt(ctx, hash, dataset, data, uint256.Int{}, func(_ context.Context, _ evm.View, logs []*types.Log) (bool, error) {
		if len(logs) != 0 {
			return false, errors.New("inert cancellation emitted logs")
		}
		return true, nil
	})
}

type effectChecker func(context.Context, evm.View, []*types.Log) (bool, error)

func (a *Adapter) receipt(ctx context.Context, hash common.Hash, dataset uint64, data []byte, value uint256.Int, effect effectChecker) (*evm.Inclusion, error) {
	if hash == (common.Hash{}) {
		return nil, errors.New("a saved proving transaction hash is required")
	}
	var raw json.RawMessage
	if err := a.client.CallContext(ctx, &raw, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("read proving receipt: %w", err)
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var wire struct {
		Status *hexutil.Uint64
		Index  *hexutil.Uint64 `json:"transactionIndex"`
		From   *common.Address
		To     *common.Address
	}
	var receipt types.Receipt
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode proving receipt identity: %w", err)
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, fmt.Errorf("decode proving receipt: %w", err)
	}
	if wire.Status == nil || uint64(*wire.Status) > 1 || wire.Index == nil || wire.From == nil || *wire.From != a.cfg.Sender || wire.To == nil || *wire.To != a.cfg.Verifier ||
		receipt.TxHash != hash || receipt.BlockHash == (common.Hash{}) || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() {
		return nil, errors.New("invalid proving receipt identity")
	}
	view := evm.View{BlockHash: receipt.BlockHash, BlockNumber: receipt.BlockNumber.Uint64()}
	index := uint64(*wire.Index)
	inBlock, err := a.receiptBlock(ctx, view, hash, index)
	if err != nil || !inBlock {
		return nil, err
	}
	var txRaw json.RawMessage
	if err := a.client.CallContext(ctx, &txRaw, "eth_getTransactionByHash", hash); err != nil {
		return nil, fmt.Errorf("read mined proving transaction: %w", err)
	}
	if len(txRaw) == 0 || bytes.Equal(txRaw, []byte("null")) {
		return nil, nil
	}
	var tx types.Transaction
	if err := json.Unmarshal(txRaw, &tx); err != nil {
		return nil, fmt.Errorf("decode mined proving transaction: %w", err)
	}
	if tx.Hash() != hash || tx.Type() != types.DynamicFeeTxType || len(tx.AccessList()) != 0 || tx.To() == nil || *tx.To() != a.cfg.Verifier || !bytes.Equal(tx.Data(), data) {
		return nil, errors.New("mined transaction differs from the saved proving call")
	}
	if amount, ok := uint256.FromBig(tx.Value()); !ok || amount != value {
		return nil, errors.New("mined transaction value differs from the saved proving call")
	}
	from, err := types.Sender(types.NewLondonSigner(tx.ChainId()), &tx)
	if err != nil || from != a.cfg.Sender {
		return nil, errors.New("mined proving transaction has an unexpected sender")
	}
	out := &evm.Inclusion{BlockHash: view.BlockHash, BlockNumber: view.BlockNumber, DataSetID: &dataset, Raw: raw}
	if uint64(*wire.Status) == types.ReceiptStatusSuccessful {
		sequence := chainevidence.LogSequence{TxHash: hash, BlockHash: view.BlockHash, BlockNumber: view.BlockNumber, TxIndex: index}
		for _, log := range receipt.Logs {
			if !sequence.Accept(log) {
				return nil, errors.New("invalid proving receipt log position")
			}
		}
		out.Success, err = effect(ctx, view, receipt.Logs)
		if err != nil {
			return nil, err
		}
	} else if len(receipt.Logs) != 0 {
		return nil, errors.New("reverted proving receipt contains logs")
	}
	inBlock, err = a.receiptBlock(ctx, view, hash, index)
	if err != nil || !inBlock {
		return nil, err
	}
	return out, nil
}

func (a *Adapter) receiptBlock(ctx context.Context, view evm.View, hash common.Hash, index uint64) (bool, error) {
	b, err := chainevidence.CanonicalBlock(ctx, a.client, view.BlockNumber, view.BlockHash)
	if err != nil {
		return false, fmt.Errorf("read proving receipt block: %w", err)
	}
	if b == nil {
		return false, nil
	}
	if !b.HasTransaction(index, hash) {
		return false, errors.New("proving transaction not at its reported canonical block position")
	}
	return true, nil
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
