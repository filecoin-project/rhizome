package proving

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/chainevidence"
	"github.com/filecoin-project/rhizome/internal/evm"
)

// Receipt returns canonical inclusion of the exact signed attempt. Success
// denotes the intended effect; a replay that executes on a different period
// consumes the nonce but is not evidence for the saved action. Raw retains the
// original RPC status. Missing or orphaned inclusion remains unresolved.
func (a *Adapter) Receipt(ctx context.Context, hash common.Hash, action Action) (*evm.Inclusion, error) {
	e, err := decodeAction(action)
	if err != nil {
		return nil, err
	}
	return a.receipt(ctx, hash, e.Dataset, action.Calldata, action.Value, func(ctx context.Context, view evm.View, logs []*types.Log) (bool, error) {
		if action.Kind == Prove {
			return a.proofEffect(ctx, view, e, action.Value, logs)
		}
		return a.transitionEffect(ctx, view, e, logs)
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
	selector := crypto.Keccak256Hash([]byte("DataSetNotLive()"))
	return dataErr.ErrorData() == hexutil.Encode(selector[:4])
}

func cancellationData(dataset uint64) ([]byte, error) {
	if dataset == 0 {
		return nil, errors.New("a verifier dataset ID is required")
	}
	return contract.Pack("getDataSetLeafCount", uintArg(dataset))
}

// ReceiptCancellation treats both statuses as canonical nonce consumption.
func (a *Adapter) ReceiptCancellation(ctx context.Context, hash common.Hash, dataset uint64) (*evm.Inclusion, error) {
	data, err := cancellationData(dataset)
	if err != nil {
		return nil, err
	}
	return a.receipt(ctx, hash, dataset, data, new(big.Int), func(_ context.Context, _ evm.View, logs []*types.Log) (bool, error) {
		if len(logs) != 0 {
			return false, errors.New("inert cancellation emitted logs")
		}
		return true, nil
	})
}

type effectChecker func(context.Context, evm.View, []*types.Log) (bool, error)

func (a *Adapter) receipt(ctx context.Context, hash common.Hash, dataset uint64, data []byte, value *big.Int, effect effectChecker) (*evm.Inclusion, error) {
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
	if tx.Hash() != hash || tx.Type() != types.DynamicFeeTxType || len(tx.AccessList()) != 0 || tx.To() == nil || *tx.To() != a.cfg.Verifier || tx.Value().Cmp(value) != 0 || !bytes.Equal(tx.Data(), data) {
		return nil, errors.New("mined transaction differs from the saved proving call")
	}
	from, err := types.Sender(types.NewLondonSigner(tx.ChainId()), &tx)
	if err != nil || from != a.cfg.Sender {
		return nil, errors.New("mined proving transaction has an unexpected sender")
	}
	out := &evm.Inclusion{BlockHash: view.BlockHash, BlockNumber: view.BlockNumber, DataSetID: uintArg(dataset), Raw: raw}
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

func (a *Adapter) proofEffect(ctx context.Context, view evm.View, e expected, value *big.Int, logs []*types.Log) (bool, error) {
	possession := contract.Events["PossessionProven"]
	fee := contract.Events["ProofFeePaid"]
	set := common.BigToHash(uintArg(e.Dataset))
	var paid, proven bool
	match := true
	for _, log := range logs {
		if log.Address != a.cfg.Verifier || len(log.Topics) == 0 {
			continue
		}
		switch log.Topics[0] {
		case fee.ID:
			if paid || len(log.Topics) != 2 || log.Topics[1] != set {
				return false, errors.New("unexpected proof fee event")
			}
			fields, err := chainevidence.UnpackCanonical(fee.Inputs.NonIndexed(), log.Data)
			if err != nil || fields[0].(*big.Int).Cmp(value) > 0 {
				return false, errors.New("invalid proof fee event")
			}
			paid = true
		case possession.ID:
			if !paid || proven || len(log.Topics) != 2 || log.Topics[1] != set {
				return false, errors.New("unexpected possession proven event")
			}
			fields, err := chainevidence.UnpackCanonical(possession.Inputs.NonIndexed(), log.Data)
			if err != nil {
				return false, fmt.Errorf("decode possession proven event: %w", err)
			}
			positions := *abi.ConvertType(fields[0], new([]offset)).(*[]offset)
			if len(positions) != len(e.Targets) {
				return false, errors.New("proof receipt has the wrong challenge count")
			}
			for i, pos := range positions {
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
	reads := []readRequest{
		{name: "provingActivationEpoch", target: listener, args: []any{id}},
		{name: "provenPeriods", target: listener, args: []any{id, uintArg(period)}},
		{name: "getNextChallengeEpoch", target: a.cfg.Verifier, args: []any{id}},
		{name: "getChallengeRange", target: a.cfg.Verifier, args: []any{id}},
		{name: "getRandomness", target: a.cfg.Verifier, args: []any{uintArg(s.Challenge)}},
	}
	pieceReads, byPiece := a.pieceReads(id, e.Targets)
	const periodReads = 5
	reads = append(reads, pieceReads...)
	if err := a.readAll(ctx, view, reads); err != nil {
		return false, err
	}
	if reads[0].values[0].(*big.Int).Cmp(uintArg(s.Activation)) != 0 || !reads[1].values[0].(bool) ||
		reads[2].values[0].(*big.Int).Cmp(uintArg(s.Challenge)) != 0 || reads[3].values[0].(*big.Int).Cmp(uintArg(s.Range)) != 0 ||
		common.BigToHash(reads[4].values[0].(*big.Int)) != e.Seed {
		return false, nil
	}
	for _, t := range e.Targets {
		value := reads[periodReads+byPiece[t.Piece]].values[0]
		cid := abi.ConvertType(value, new(struct{ Data []byte })).(*struct{ Data []byte })
		if crypto.Keccak256Hash(cid.Data) != t.CID {
			return false, nil
		}
	}
	return true, nil
}

func (a *Adapter) transitionEffect(ctx context.Context, view evm.View, e expected, logs []*types.Log) (bool, error) {
	event := contract.Events["NextProvingPeriod"]
	faultEvent := contract.Events["FaultRecord"]
	id := uintArg(e.Dataset)
	set := common.BigToHash(id)
	var found, nonempty, faulted bool
	var faults, faultDeadline uint64
	for _, log := range logs {
		if log.Address != a.cfg.Verifier || len(log.Topics) == 0 || log.Topics[0] != event.ID {
			if log.Address == a.cfg.FWSS && len(log.Topics) != 0 && log.Topics[0] == faultEvent.ID {
				if faulted || len(log.Topics) != 2 || log.Topics[1] != set {
					return false, errors.New("unexpected proving fault event")
				}
				fields, err := chainevidence.UnpackCanonical(faultEvent.Inputs.NonIndexed(), log.Data)
				if err != nil || !fields[0].(*big.Int).IsUint64() || !fields[1].(*big.Int).IsUint64() {
					return false, errors.New("invalid proving fault event")
				}
				faults, faultDeadline = fields[0].(*big.Int).Uint64(), fields[1].(*big.Int).Uint64()
				faulted = true
			}
			continue
		}
		if found || len(log.Topics) != 2 || log.Topics[1] != set {
			return false, errors.New("unexpected next proving period event")
		}
		fields, err := chainevidence.UnpackCanonical(event.Inputs.NonIndexed(), log.Data)
		if err != nil || fields[0].(*big.Int).Cmp(uintArg(e.NextChallenge)) != 0 {
			return false, errors.New("next proving period event differs from the saved call")
		}
		nonempty = fields[1].(*big.Int).Sign() != 0
		found = true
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
	reads := []readRequest{
		{name: "provingActivationEpoch", target: listener, args: []any{id}},
		{name: "provingDeadline", target: listener, args: []any{id}},
		{name: "getNextChallengeEpoch", target: a.cfg.Verifier, args: []any{id}},
	}
	if err := a.readAll(ctx, view, reads); err != nil {
		return false, err
	}
	return reads[0].values[0].(*big.Int).Cmp(uintArg(activation)) == 0 && reads[1].values[0].(*big.Int).Cmp(uintArg(deadline)) == 0 &&
		reads[2].values[0].(*big.Int).Cmp(uintArg(e.NextChallenge)) == 0, nil
}
