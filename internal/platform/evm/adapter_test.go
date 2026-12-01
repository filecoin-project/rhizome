package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
)

type testChain struct {
	block       *chainevidence.Block
	cfg         Config
	calldata    []byte
	value       *big.Int
	reject      error
	listenerErr error
	tx          map[string]any
	receipt     map[string]any
	broadcasted []byte
}

func newTestAdapter(t *testing.T, stub *testChain) *Adapter {
	t.Helper()
	chain := rpc.NewServer()
	t.Cleanup(chain.Stop)
	if err := chain.RegisterName("eth", stub); err != nil {
		t.Fatal(err)
	}
	client := rpc.DialInProc(chain)
	t.Cleanup(client.Close)
	signer, err := NewLocalSigner(fixtureKey)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(stub.cfg, ethclient.NewClient(client), signer)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func fixtureBlock() *chainevidence.Block {
	number := hexutil.Uint64(37)
	return &chainevidence.Block{Hash: common.HexToHash("0x173d"), Number: &number}
}

func (s *testChain) GetBlockByNumber(_ context.Context, at string, full bool) (*chainevidence.Block, error) {
	if full || at != "latest" && at != "0x25" {
		return nil, errors.New("unexpected block query")
	}
	return s.block, nil
}

func (s *testChain) Call(_ context.Context, call callArgs, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if at.BlockHash == nil || *at.BlockHash != s.block.Hash || !at.RequireCanonical || call.From != s.cfg.Sender {
		return nil, errors.New("call was not pinned to canonical admission view")
	}
	pdp := contractevents.PDPABI
	deposit := pdp.Methods["FIL_CLEANUP_DEPOSIT"]
	if call.To == s.cfg.Verifier && bytes.Equal(call.Data, deposit.ID) && call.Value == nil {
		return deposit.Outputs.Pack(s.value)
	}
	listener := pdp.Methods["getDataSetListener"]
	if call.To == s.cfg.Verifier && bytes.HasPrefix(call.Data, listener.ID) && call.Value == nil {
		if s.listenerErr != nil {
			return nil, s.listenerErr
		}
		return listener.Outputs.Pack(s.cfg.FWSS)
	}
	fwss := contractevents.FWSSABI
	dataset := fwss.Methods["getDataSet"]
	if call.To == s.cfg.FWSS && bytes.HasPrefix(call.Data, dataset.ID) && call.Value == nil {
		zero := big.NewInt(0)
		return dataset.Outputs.Pack(contractevents.DataSetInfoView{
			PdpRailId: big.NewInt(1), CacheMissRailId: zero, CdnRailId: zero,
			Payer: s.cfg.Sender, Payee: s.cfg.Payee, ServiceProvider: s.cfg.Sender,
			CommissionBps: zero, ClientDataSetId: big.NewInt(12345), PdpEndEpoch: zero, ProviderId: zero,
			PendingOneTimePayments: zero, LifecycleReserveBalance: zero, DataSetId: big.NewInt(42),
		})
	}
	return nil, errors.New("unexpected eth_call")
}

func (s *testChain) EstimateGas(_ context.Context, call callArgs, at rpc.BlockNumberOrHash) (hexutil.Uint64, error) {
	if err := s.exactCall(call, at); err != nil {
		return 0, err
	}
	if s.reject != nil {
		return 0, s.reject
	}
	return 1500, nil
}

func (s *testChain) exactCall(call callArgs, at rpc.BlockNumberOrHash) error {
	if at.BlockHash == nil || *at.BlockHash != s.block.Hash || !at.RequireCanonical || call.From != s.cfg.Sender || call.To != s.cfg.Verifier || call.Value == nil || (*big.Int)(call.Value).Cmp(s.value) != 0 || !bytes.Equal(call.Data, s.calldata) {
		return errors.New("incorrect execution view or verifier call")
	}
	return nil
}

type rejected string

func (rejected) Error() string    { return "contract data not for the API response" }
func (rejected) ErrorCode() int   { return 3 }
func (e rejected) ErrorData() any { return string(e) }

func TestEstimateGasLimitUsesTheExactPinnedCall(t *testing.T) {
	cfg := fixtureConfig()
	stub := &testChain{cfg: cfg, block: fixtureBlock(), value: big.NewInt(1_000_000)}
	a := newTestAdapter(t, stub)
	ctx := t.Context()
	combined := sdkCombined(t, cfg, common.FromHex(fixtureAdd))
	auth, err := a.VerifyAuthorizationAgainstChain(ctx, combined)
	if err != nil {
		t.Fatal(err)
	}
	if auth.View.BlockHash != stub.block.Hash || auth.View.BlockNumber != 37 || auth.Value.Cmp(stub.value) != 0 {
		t.Fatalf("wrong acceptance view or cleanup value: %+v", auth)
	}
	stub.calldata = auth.Calldata
	limit, err := a.EstimateGasLimit(ctx, auth.Calldata, auth.Value, auth.View)
	if err != nil || limit != 1500 {
		t.Fatalf("gas estimation did not return pinned gas: limit=%d err=%v", limit, err)
	}
	stub.reject = rejected("0x")
	if _, err := a.EstimateGasLimit(ctx, auth.Calldata, auth.Value, auth.View); err != ErrSimulationRejected {
		t.Fatalf("explicit revert not separated from uncertainty: %v", err)
	}
	stub.reject = errors.New("upstream unavailable")
	if _, err := a.EstimateGasLimit(ctx, auth.Calldata, auth.Value, auth.View); err == nil || errors.Is(err, ErrSimulationRejected) {
		t.Fatalf("uncertainty misclassified as revert: %v", err)
	}

	auth, err = a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg))
	if err != nil || auth.Value.Sign() != 0 || auth.ClientDataSetID.Int64() != 12345 {
		t.Fatalf("append did not use the configured FWSS dataset relation or zero value: %+v, %v", auth, err)
	}
	stub.listenerErr = rejected("0x5d946944") // DataSetNotLive()
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("deleted dataset must be invalid: %v", err)
	}
	stub.listenerErr = errors.New("upstream unavailable")
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg)); err == nil || errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("unavailable dataset relation misclassified as invalid: %v", err)
	}
}

func (s *testChain) GasPrice(context.Context) (*hexutil.Big, error) {
	return (*hexutil.Big)(big.NewInt(4)), nil
}

func (s *testChain) MaxPriorityFeePerGas(context.Context) (*hexutil.Big, error) {
	return (*hexutil.Big)(big.NewInt(1)), nil
}

func (s *testChain) SendRawTransaction(_ context.Context, bytes hexutil.Bytes) (common.Hash, error) {
	s.broadcasted = bytes
	var tx types.Transaction
	if err := tx.UnmarshalBinary(bytes); err != nil {
		return common.Hash{}, err
	}
	return tx.Hash(), nil
}

func (s *testChain) GetTransactionByHash(context.Context, common.Hash) (map[string]any, error) {
	return s.tx, nil
}

func (s *testChain) GetTransactionReceipt(context.Context, common.Hash) (map[string]any, error) {
	return s.receipt, nil
}

func jsonFields(t *testing.T, item any) map[string]any {
	t.Helper()
	data, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func TestSignedAttemptReceiptRequiresOrderedCanonicalEvidence(t *testing.T) {
	cfg := fixtureConfig()
	stub := &testChain{cfg: cfg, block: fixtureBlock()}
	a := newTestAdapter(t, stub)
	ctx := t.Context()
	auth, err := a.VerifySignedRequest(sdkCombined(t, cfg, common.FromHex(fixtureAdd)), nil)
	if err != nil {
		t.Fatal(err)
	}
	value := big.NewInt(1_000_000)
	signed, err := a.Sign(ctx, 12, auth.Calldata, value, 1500)
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.broadcasted) != 0 {
		t.Fatal("sign escaped before durable broadcast")
	}
	if err := a.Broadcast(ctx, signed.Raw); err != nil || !bytes.Equal(stub.broadcasted, signed.Raw) {
		t.Fatalf("broadcast did not send the saved bytes: %v", err)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(signed.Raw); err != nil {
		t.Fatal(err)
	}
	stub.block.Transactions = []common.Hash{signed.Hash}
	stub.tx = jsonFields(t, &tx)
	stub.tx["blockNumber"], stub.tx["blockHash"], stub.tx["from"] = stub.block.Number, stub.block.Hash, cfg.Sender

	set := common.BigToHash(big.NewInt(44))
	var logs []*types.Log
	log := func(address common.Address, data []byte, topics ...common.Hash) {
		if data == nil {
			data = []byte{}
		}
		logs = append(logs, &types.Log{Address: address, Data: data, Topics: topics, BlockHash: stub.block.Hash, BlockNumber: 37, TxHash: signed.Hash, Index: 5 + uint(len(logs))})
	}

	created := contractevents.FWSSDataSetCreated
	log(cfg.FWSS, mustPack(t, created.Inputs.NonIndexed(), big.NewInt(9), new(big.Int), new(big.Int), cfg.Sender, cfg.Sender, cfg.Payee, []string{"title"}, []string{"dataset β"}), created.ID, set, common.BigToHash(big.NewInt(1)))
	log(cfg.Verifier, nil, contractevents.PDPDataSetCreated.ID, set, common.BytesToHash(cfg.Sender[:]))
	packed := make([]contractevents.CidsPackedCid, len(auth.Pieces))
	for i, p := range auth.Pieces {
		packed[i] = contractevents.CidsPackedCid{Header: common.BytesToHash(p.Bytes[:len(p.Bytes)-32]), Root: [32]byte(p.Bytes[len(p.Bytes)-32:])}
	}
	batch := contractevents.PDPPiecesAddedV2
	log(cfg.Verifier, mustPack(t, batch.Inputs.NonIndexed(), new(big.Int), packed[:2]), batch.ID, set)
	log(cfg.Verifier, mustPack(t, batch.Inputs.NonIndexed(), big.NewInt(2), packed[2:]), batch.ID, set)
	added := contractevents.FWSSPieceAdded
	for i, p := range auth.Pieces {
		var keys, values []string
		if i == 1 {
			keys, values = []string{"title"}, []string{"piece β"}
		}
		log(cfg.FWSS, mustPack(t, added.Inputs.NonIndexed(), contractevents.CidsCid{Data: p.Bytes}, keys, values), added.ID, set, common.BigToHash(big.NewInt(int64(i))))
	}
	receipt := &types.Receipt{TxHash: signed.Hash, Status: 1, Logs: logs, BlockHash: stub.block.Hash, BlockNumber: big.NewInt(37)}
	loadReceipt := func() {
		stub.receipt = jsonFields(t, receipt)
		stub.receipt["from"], stub.receipt["to"] = cfg.Sender, cfg.Verifier
	}
	loadReceipt()
	out, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value)
	if err != nil || out == nil || !out.Success || out.DataSetID.Int64() != 44 || fmt.Sprint(out.PieceIDs) != "[0 1 2]" {
		t.Fatalf("canonical combined operation did not yield ordered IDs: %+v, %v", out, err)
	}

	if _, err := a.Receipt(ctx, signed.Hash, auth.Calldata, new(big.Int)); err == nil {
		t.Fatal("accepted a receipt for a different value")
	}
	index := logs[1].Index
	logs[1].Index = logs[0].Index
	loadReceipt()
	if out, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value); out != nil || err == nil {
		t.Fatalf("accepted duplicate block-wide log index: %+v, %v", out, err)
	}
	logs[1].Index = index
	wrong := logs[4].Topics[2]
	logs[4].Topics[2] = common.BigToHash(big.NewInt(7)) // CID and event count still agree.
	loadReceipt()
	if _, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value); err == nil {
		t.Fatal("accepted inconsistent piece IDs across verifier and FWSS")
	}
	logs[4].Topics[2] = wrong
	data := logs[4].Data
	for _, malformed := range [][]byte{{}, data[:32]} {
		logs[4].Data = malformed
		loadReceipt()
		if out, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value); out != nil || err == nil {
			t.Fatalf("accepted a piece event with %d data bytes: %+v, %v", len(malformed), out, err)
		}
	}
	logs[4].Data = append(bytes.Clone(data), make([]byte, 32)...)
	loadReceipt()
	if out, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value); err != nil || out == nil || !out.Success || fmt.Sprint(out.PieceIDs) != "[0 1 2]" {
		t.Fatalf("equivalent event encoding did not yield the saved outcomes: %+v, %v", out, err)
	}
	logs[4].Data = data
	legacy := chainevidence.MustABI(`[{"type":"event","name":"PiecesAdded","inputs":[{"type":"uint256","indexed":true},{"type":"uint256[]"},{"type":"tuple[]","components":[{"name":"data","type":"bytes"}]}]}]`).Events["PiecesAdded"]
	cids := make([]contractevents.CidsCid, len(auth.Pieces))
	for i, piece := range auth.Pieces {
		cids[i] = contractevents.CidsCid{Data: piece.Bytes}
	}
	oldBatch := *logs[2]
	oldBatch.Topics = []common.Hash{legacy.ID, set}
	oldBatch.Data = mustPack(t, legacy.Inputs.NonIndexed(), []*big.Int{new(big.Int), big.NewInt(1), big.NewInt(2)}, cids)
	receipt.Logs = append([]*types.Log{logs[0], logs[1], &oldBatch}, logs[4:]...)
	loadReceipt()
	if out, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value); out != nil || err == nil {
		t.Fatalf("legacy verifier event counted as append evidence: %+v, %v", out, err)
	}
	receipt.Logs = logs
	loadReceipt()
	stub.block.Hash = common.HexToHash("0xabcd")
	if out, err := a.Receipt(ctx, signed.Hash, auth.Calldata, value); out != nil || err != nil {
		t.Fatalf("orphaned receipt must be unresolved: %+v %v", out, err)
	}
	stub.block = nil
	if canonical, err := a.Canonical(ctx, 37, receipt.BlockHash); canonical || err != nil {
		t.Fatalf("shorter fork must invalidate higher blocks: %t %v", canonical, err)
	}
}
