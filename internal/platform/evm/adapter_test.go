package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/placementprofile"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

type testChain struct {
	block        *chainevidence.Block
	cfg          Config
	calldata     []byte
	value        *big.Int
	reject       error
	listenerErr  error
	datasetID    *big.Int
	historic     *chainevidence.Block
	other        *chainevidence.Block
	finalized    *chainevidence.Block
	finalizedErr error
	receipt      map[string]any
	broadcasted  []byte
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
	if full {
		return nil, errors.New("unexpected full block query")
	}
	if at == "finalized" {
		return s.finalized, s.finalizedErr
	}
	if s.block != nil && (at == "latest" || at == hexutil.EncodeUint64(uint64(*s.block.Number))) {
		return s.block, nil
	}
	if s.historic != nil && at == hexutil.EncodeUint64(uint64(*s.historic.Number)) {
		return s.historic, nil
	}
	return nil, nil
}

func (s *testChain) GetBlockByHash(_ context.Context, hash common.Hash, full bool) (*chainevidence.Block, error) {
	if full {
		return nil, errors.New("unexpected full block query")
	}
	for _, block := range []*chainevidence.Block{s.block, s.historic, s.other} {
		if block != nil && block.Hash == hash {
			return block, nil
		}
	}
	return nil, nil
}

type fixtureCreation struct {
	Signed
	Calldata []byte
	Value    uint256.Int
}

func (s *testChain) retainCreation(t *testing.T, a *Adapter, block *chainevidence.Block) fixtureCreation {
	t.Helper()
	auth := mustVerifyCreation(t, a, s.cfg)
	value := uint256.FromUint64(1000)
	signed, err := a.Sign(t.Context(), 12, auth.Calldata, value, 1500)
	if err != nil {
		t.Fatal(err)
	}
	block.Transactions = []common.Hash{signed.Hash}
	s.loadReceipt(t, creationReceipt(t, s.cfg, block, signed.Hash, auth, 42, 1))
	return fixtureCreation{Signed: signed, Calldata: auth.Calldata, Value: value}
}

func retainedCreation(a *Adapter, attempt *fixtureCreation) CreationLookup {
	return func(ctx context.Context, view View, id uint256.Int) (*Inclusion, string, error) {
		if id != uint256.FromUint64(12345) {
			return nil, "", errors.New("unexpected client dataset ID")
		}
		if attempt == nil {
			return nil, "", nil
		}
		inclusion, err := a.Receipt(ctx, attempt.Signed, 12, attempt.Calldata, attempt.Value)
		if err != nil || inclusion == nil {
			return nil, "", err
		}
		applies, err := a.IsAncestor(ctx, view, View{BlockNumber: inclusion.BlockNumber, BlockHash: inclusion.BlockHash})
		if err != nil || !applies {
			return nil, "", err
		}
		return inclusion, placementprofile.Standard, nil
	}
}

func TestAppendRejectsExternalCreation(t *testing.T) {
	cfg := fixtureConfig()
	stub := &testChain{cfg: cfg, block: fixtureBlock()}
	a := newTestAdapter(t, stub)
	stub.retainCreation(t, a, stub.block)
	if _, err := a.VerifyAuthorizationAgainstChain(t.Context(), sdkAppend(t, cfg), retainedCreation(a, nil)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("external dataset with the same payer and provider route was not rejected: %v", err)
	}
}

func TestAppendCreationCannotBeRetargetedOnFork(t *testing.T) {
	cfg := fixtureConfig()
	stub := &testChain{cfg: cfg, block: fixtureBlock()}
	a, ctx := newTestAdapter(t, stub), t.Context()
	req := sdkAppend(t, cfg)
	attempt := stub.retainCreation(t, a, stub.block)
	lookup := retainedCreation(a, &attempt)
	auth, err := a.VerifyAuthorizationAgainstChain(ctx, req, lookup)
	if err != nil {
		t.Fatal(err)
	}
	pin := *auth.Append
	if valid, err := a.CheckAppend(ctx, pin); !valid || err != nil {
		t.Fatalf("correct original route not usable: valid=%t error=%v", valid, err)
	}
	stub.block.Hash = common.HexToHash("0x2222")
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, req, lookup); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("an orphaned local receipt authorized a new append: %v", err)
	}
	if valid, err := a.CheckAppend(ctx, pin); valid || err != nil {
		t.Fatalf("allowed issue onto another creation with identical IDs and route: valid=%t error=%v", valid, err)
	}
	inclusion := &Inclusion{BlockNumber: 37, BlockHash: stub.block.Hash, DataSetID: req.DataSetID, Success: true}
	if valid, err := a.CheckAppendInclusion(ctx, pin, inclusion); valid || err != nil {
		t.Fatalf("correlated an escaped receipt to the replacement creation: valid=%t error=%v", valid, err)
	}
}

func TestAppendUsesExactRetainedCreationReceipt(t *testing.T) {
	cfg := fixtureConfig()
	head, creation := hexutil.Uint64(8772), hexutil.Uint64(8771)
	historic := common.HexToHash("0x0456")
	stub := &testChain{cfg: cfg,
		block:    &chainevidence.Block{Hash: common.HexToHash("0x0123"), ParentHash: historic, Number: &head},
		historic: &chainevidence.Block{Hash: historic, Number: &creation}}
	a, ctx := newTestAdapter(t, stub), t.Context()
	attempt := stub.retainCreation(t, a, stub.historic)
	req := sdkAppend(t, cfg)
	auth, err := a.VerifyAuthorizationAgainstChain(ctx, req, retainedCreation(a, &attempt))
	if err != nil || auth.Append == nil ||
		auth.Append.Creation != (View{BlockNumber: uint64(creation), BlockHash: stub.historic.Hash}) ||
		auth.RequiredProfile != placementprofile.Standard {
		t.Fatalf("exact retained receipt did not authorize append: pin=%+v err=%v", auth.Append, err)
	}
	if valid, err := a.CheckAppend(ctx, *auth.Append); err != nil || !valid {
		t.Fatalf("older anchored creation should allow issue: valid=%t err=%v", valid, err)
	}
	savedHead := stub.block
	stub.other = &chainevidence.Block{Hash: common.HexToHash("0x0789"), Number: &creation}
	stub.block = &chainevidence.Block{Hash: common.HexToHash("0x078a"), ParentHash: stub.other.Hash, Number: &head}
	// The separate EVM height read still returns the original creation.
	// Following the head's parent identifies the replacement.
	if valid, err := a.CheckAppend(ctx, *auth.Append); err != nil || valid {
		t.Fatalf("issue accepted unrelated canonical height evidence: valid=%t err=%v", valid, err)
	}
	inclusion := &Inclusion{BlockNumber: uint64(head), BlockHash: stub.block.Hash, Success: true, DataSetID: req.DataSetID}
	if valid, err := a.CheckAppendInclusion(ctx, *auth.Append, inclusion); err != nil || valid {
		t.Fatalf("receipt accepted unrelated canonical height evidence: valid=%t err=%v", valid, err)
	}
	stub.block = savedHead
	wrong := attempt
	wrong.Value = uint256.FromUint64(999)
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, req, retainedCreation(a, &wrong)); err == nil {
		t.Fatal("receipt authorized append despite a different retained creation call")
	}
	stub.loadReceipt(t, creationReceipt(t, cfg, stub.historic, attempt.Hash,
		mustVerifyCreation(t, a, cfg), 43, 1))
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, req, retainedCreation(a, &attempt)); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("receipt for a different verifier dataset authorized append: %v", err)
	}
}

func mustVerifyCreation(t *testing.T, a *Adapter, cfg Config) Authorization {
	t.Helper()
	auth, err := a.VerifySignedRequest(sdkCombined(t, cfg, common.FromHex(fixtureAdd)), nil)
	if err != nil {
		t.Fatal(err)
	}
	return auth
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
	provider := pdp.Methods["getDataSetStorageProvider"]
	if call.To == s.cfg.Verifier && bytes.HasPrefix(call.Data, provider.ID) && call.Value == nil {
		return provider.Outputs.Pack(s.cfg.Sender, common.Address{})
	}
	fwss := contractevents.FWSSABI
	dataset := fwss.Methods["getDataSet"]
	if call.To == s.cfg.FWSS && bytes.HasPrefix(call.Data, dataset.ID) && call.Value == nil {
		zero := big.NewInt(0)
		setID := s.datasetID
		if setID == nil {
			setID = big.NewInt(42)
		}
		return dataset.Outputs.Pack(contractevents.DataSetInfoView{
			PdpRailId: big.NewInt(1), CacheMissRailId: zero, CdnRailId: zero,
			Payer: s.cfg.Sender, Payee: s.cfg.Payee, ServiceProvider: s.cfg.Sender,
			CommissionBps: zero, ClientDataSetId: big.NewInt(12345), PdpEndEpoch: zero, ProviderId: big.NewInt(1),
			PendingOneTimePayments: zero, LifecycleReserveBalance: zero, DataSetId: setID,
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
	stub := &testChain{cfg: cfg, block: fixtureBlock(), value: new(big.Int).SetBit(big.NewInt(1_000_000), 255, 1)}
	a := newTestAdapter(t, stub)
	ctx := t.Context()
	combined := sdkCombined(t, cfg, common.FromHex(fixtureAdd))
	auth, err := a.VerifyAuthorizationAgainstChain(ctx, combined, nil)
	if err != nil {
		t.Fatal(err)
	}
	if auth.View.BlockHash != stub.block.Hash || auth.View.BlockNumber != 37 || auth.Value.Big().Cmp(stub.value) != 0 {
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

	attempt := stub.retainCreation(t, a, stub.block)
	lookup := retainedCreation(a, &attempt)
	auth, err = a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg), lookup)
	if err != nil || !auth.Value.IsZero() || auth.ClientDataSetID != uint256.FromUint64(12345) || auth.DataSetID == nil || *auth.DataSetID != 42 ||
		auth.RequiredProfile != placementprofile.Standard || auth.Append == nil || auth.Append.Creation != auth.View {
		t.Fatalf("append did not use the configured FWSS dataset relation or zero value: %+v, %v", auth, err)
	}
	stub.datasetID = new(big.Int).SetBit(big.NewInt(42), 64, 1)
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg), lookup); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("accepted out-of-range FWSS dataset ID matching the requested low bits: %v", err)
	}
	stub.datasetID = nil
	stub.listenerErr = rejected("0x5d946944") // DataSetNotLive()
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg), lookup); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("deleted dataset must be invalid: %v", err)
	}
	stub.listenerErr = errors.New("upstream unavailable")
	if _, err := a.VerifyAuthorizationAgainstChain(ctx, sdkAppend(t, cfg), lookup); err == nil || errors.Is(err, ErrInvalidRequest) {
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

func (s *testChain) loadReceipt(t *testing.T, receipt *types.Receipt) {
	t.Helper()
	s.receipt = jsonFields(t, receipt)
	s.receipt["from"], s.receipt["to"] = s.cfg.Sender, s.cfg.Verifier
}

func creationReceipt(t *testing.T, cfg Config, block *chainevidence.Block, hash common.Hash, auth Authorization, datasetID, railID int64) *types.Receipt {
	t.Helper()
	set := common.BigToHash(big.NewInt(datasetID))
	number := uint64(*block.Number)
	var logs []*types.Log
	log := func(address common.Address, data []byte, topics ...common.Hash) {
		if data == nil {
			data = []byte{}
		}
		logs = append(logs, &types.Log{Address: address, Data: data, Topics: topics, BlockHash: block.Hash,
			BlockNumber: number, TxHash: hash, Index: 5 + uint(len(logs))})
	}
	created := contractevents.FWSSDataSetCreated
	log(cfg.FWSS, mustPack(t, created.Inputs.NonIndexed(), big.NewInt(railID), new(big.Int), new(big.Int), cfg.Sender,
		cfg.Sender, cfg.Payee, []string{"title"}, []string{"dataset β"}), created.ID, set, common.BigToHash(big.NewInt(1)))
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
		log(cfg.FWSS, mustPack(t, added.Inputs.NonIndexed(), contractevents.CidsCid{Data: p.Bytes}, keys, values), added.ID,
			set, common.BigToHash(big.NewInt(int64(i))))
	}
	return &types.Receipt{TxHash: hash, Status: types.ReceiptStatusSuccessful, Logs: logs,
		BlockHash: block.Hash, BlockNumber: new(big.Int).SetUint64(number)}
}

func TestSignedAttemptReceiptRequiresOrderedCanonicalEvidence(t *testing.T) {
	cfg := fixtureConfig()
	stub := &testChain{cfg: cfg, block: fixtureBlock()}
	a := newTestAdapter(t, stub)
	ctx := t.Context()
	auth := mustVerifyCreation(t, a, cfg)
	fullValue := new(big.Int).SetBit(big.NewInt(1_000_000), 255, 1)
	value, ok := uint256.FromBig(fullValue)
	if !ok {
		t.Fatal("full-width transaction value did not fit uint256")
	}
	signed, err := a.Sign(ctx, 12, auth.Calldata, value, 1500)
	if err != nil {
		t.Fatal(err)
	}
	if len(stub.broadcasted) != 0 {
		t.Fatal("sign escaped before durable broadcast")
	}
	if err := a.Broadcast(ctx, signed); err != nil || !bytes.Equal(stub.broadcasted, signed.Raw) {
		t.Fatalf("broadcast did not send the saved bytes: %v", err)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(signed.Raw); err != nil {
		t.Fatal(err)
	}
	if tx.Value().Cmp(fullValue) != 0 {
		t.Fatalf("signed value = %s; want %s", tx.Value(), fullValue)
	}
	cancelData := AppendCancellationData(44)
	replacement, err := a.SignReplacement(ctx, signed, cancelData, 1600)
	if err != nil {
		t.Fatal(err)
	}
	var canceled types.Transaction
	if err := canceled.UnmarshalBinary(replacement.Raw); err != nil {
		t.Fatal(err)
	}
	if canceled.Nonce() != tx.Nonce() || canceled.Value().Sign() != 0 || !bytes.Equal(canceled.Data(), cancelData) {
		t.Fatalf("replacement did not use the original nonce and exact cancellation call")
	}
	stub.block.Transactions = []common.Hash{common.HexToHash("0xff"), replacement.Hash}
	for _, status := range []uint64{types.ReceiptStatusFailed, types.ReceiptStatusSuccessful} {
		stub.loadReceipt(t, &types.Receipt{TxHash: replacement.Hash, TransactionIndex: 1, Status: status, Logs: []*types.Log{},
			BlockHash: stub.block.Hash, BlockNumber: new(big.Int).SetUint64(uint64(*stub.block.Number))})
		got, err := a.Receipt(ctx, replacement, 12, cancelData, uint256.Int{})
		if err != nil || got == nil || got.Success != (status == types.ReceiptStatusSuccessful) || got.DataSetID != nil {
			t.Fatalf("canonical cancellation status %d: %+v, %v", status, got, err)
		}
	}
	stub.block.Transactions = []common.Hash{signed.Hash}
	set := common.BigToHash(big.NewInt(44))
	receipt := creationReceipt(t, cfg, stub.block, signed.Hash, auth, 44, 9)
	logs := receipt.Logs
	batch := contractevents.PDPPiecesAddedV2
	loadReceipt := func() { stub.loadReceipt(t, receipt) }
	verify := func() (*Inclusion, error) { return a.Receipt(ctx, signed, 12, auth.Calldata, value) }
	loadReceipt()
	out, err := verify()
	if err != nil || out == nil || !out.Success || out.DataSetID == nil || *out.DataSetID != 44 || !slices.Equal(out.PieceIDs, []uint64{0, 1, 2}) {
		t.Fatalf("canonical combined operation did not yield ordered IDs: %+v, %v", out, err)
	}

	for _, tc := range []struct {
		name    string
		attempt Signed
		nonce   uint64
		value   uint256.Int
	}{
		{"invalid encoding", Signed{Hash: signed.Hash, Raw: []byte{0xff}}, 12, value},
		{"wrong bytes", Signed{Hash: signed.Hash, Raw: replacement.Raw}, 12, value},
		{"wrong attempt", replacement, 12, value},
		{"wrong nonce", signed, 13, value},
		{"wrong value", signed, 12, uint256.Int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := a.Receipt(ctx, tc.attempt, tc.nonce, auth.Calldata, tc.value); got != nil || err == nil {
				t.Fatalf("mismatched signed receipt: %+v, %v", got, err)
			}
		})
	}
	for _, index := range []any{nil, "0x1", "0x10000000000000000"} {
		stub.receipt["transactionIndex"] = index
		if got, err := verify(); got != nil || err == nil {
			t.Fatalf("invalid receipt index %v: %+v, %v", index, got, err)
		}
	}
	loadReceipt()
	stub.block.Transactions[0] = replacement.Hash
	if got, err := verify(); got != nil || err == nil {
		t.Fatalf("different transaction at the reported position: %+v, %v", got, err)
	}
	stub.block.Transactions[0] = signed.Hash

	// Consistently oversized IDs in both event streams must not be truncated.
	oversizedSet := common.BigToHash(new(big.Int).SetBit(big.NewInt(44), 64, 1))
	for _, event := range logs {
		event.Topics[1] = oversizedSet
	}
	loadReceipt()
	if out, err := verify(); out != nil || err == nil {
		t.Fatalf("accepted out-of-range dataset ID: %+v, %v", out, err)
	}
	for _, event := range logs {
		event.Topics[1] = set
	}
	batchData := logs[2].Data
	originalBatch, err := batch.Decode(logs[2])
	if err != nil {
		t.Fatal(err)
	}
	logs[2].Data = mustPack(t, batch.Inputs.NonIndexed(), new(big.Int).SetUint64(math.MaxUint64), originalBatch.PieceCids)
	loadReceipt()
	if out, err := verify(); out != nil || err == nil || !strings.Contains(err.Error(), "verifier packed piece IDs exceed uint64") {
		t.Fatalf("accepted or misclassified a packed batch crossing uint64: %+v, %v", out, err)
	}
	logs[2].Data = batchData
	logs[4].Topics[2] = common.BigToHash(new(big.Int).SetBit(new(big.Int), 64, 1))
	loadReceipt()
	if out, err := verify(); out != nil || err == nil {
		t.Fatalf("accepted oversized FWSS piece ID with matching low bits: %+v, %v", out, err)
	}
	logs[4].Topics[2] = common.Hash{}
	loadReceipt()

	index := logs[1].Index
	logs[1].Index = logs[0].Index
	loadReceipt()
	if out, err := verify(); out != nil || err == nil {
		t.Fatalf("accepted duplicate block-wide log index: %+v, %v", out, err)
	}
	logs[1].Index = index
	wrong := logs[4].Topics[2]
	logs[4].Topics[2] = common.BigToHash(big.NewInt(7)) // CID and event count still agree.
	loadReceipt()
	if _, err := verify(); err == nil {
		t.Fatal("accepted inconsistent piece IDs across verifier and FWSS")
	}
	logs[4].Topics[2] = wrong
	data := logs[4].Data
	for _, malformed := range [][]byte{{}, data[:32]} {
		logs[4].Data = malformed
		loadReceipt()
		if out, err := verify(); out != nil || err == nil {
			t.Fatalf("accepted a piece event with %d data bytes: %+v, %v", len(malformed), out, err)
		}
	}
	logs[4].Data = append(bytes.Clone(data), make([]byte, 32)...)
	loadReceipt()
	if out, err := verify(); err != nil || out == nil || !out.Success || !slices.Equal(out.PieceIDs, []uint64{0, 1, 2}) {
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
	if out, err := verify(); out != nil || err == nil {
		t.Fatalf("legacy verifier event counted as append evidence: %+v, %v", out, err)
	}
	receipt.Logs = logs
	loadReceipt()
	stub.block.Hash = common.HexToHash("0xabcd")
	if out, err := verify(); out != nil || err != nil {
		t.Fatalf("orphaned receipt must be unresolved: %+v %v", out, err)
	}
	stub.block = nil
	if canonical, err := a.Canonical(ctx, 37, receipt.BlockHash); canonical || err != nil {
		t.Fatalf("shorter fork must invalidate higher blocks: %t %v", canonical, err)
	}
}

func TestRecheckReceiptBlockRequiresCanonicalFinalityEvidence(t *testing.T) {
	receipt := fixtureBlock()
	orphan := &chainevidence.Block{Hash: common.HexToHash("0xdead"), Number: receipt.Number}
	earlier := &chainevidence.Block{Hash: common.HexToHash("0x36"), Number: new(hexutil.Uint64(36))}
	anchor := &chainevidence.Block{Hash: common.HexToHash("0x38"), Number: new(hexutil.Uint64(38))}
	conflicting := &chainevidence.Block{Hash: common.HexToHash("0xc38"), Number: anchor.Number}
	linked := *anchor
	linked.ParentHash = receipt.Hash
	for _, tt := range []struct {
		name                             string
		atReceipt, atAnchor, taggedFinal *chainevidence.Block
		tagErr                           error
		untrusted                        bool
		canonical, finalized, uncertain  bool
	}{
		{name: "finalized receipt itself", atReceipt: receipt, taggedFinal: receipt, canonical: true, finalized: true},
		{name: "receipt before verified final block", atReceipt: receipt, atAnchor: anchor, taggedFinal: anchor, canonical: true, finalized: true},
		{name: "height alone does not finalize an orphan", atReceipt: orphan, atAnchor: anchor, taggedFinal: anchor},
		{name: "conflicting finalized anchor", atReceipt: orphan, atAnchor: conflicting, taggedFinal: anchor, uncertain: true},
		{name: "conflicting finalized tag at receipt height", atReceipt: orphan, taggedFinal: receipt, uncertain: true},
		{name: "conflicting parent behind verified anchor", atReceipt: orphan, atAnchor: &linked, taggedFinal: &linked, uncertain: true},
		{name: "unfinalized", atReceipt: receipt, taggedFinal: earlier, canonical: true},
		{name: "finalized tag unsupported", atReceipt: receipt, tagErr: errors.New("unsupported block tag"), canonical: true},
		{name: "finalized tag unavailable", atReceipt: receipt, canonical: true},
		{name: "unfinalized fork without finalized tag", atReceipt: orphan},
		{name: "lagging finalized block index", atReceipt: orphan, taggedFinal: anchor, uncertain: true},
		{name: "lagging canonical index", atAnchor: anchor, taggedFinal: anchor, uncertain: true},
		{name: "untrusted RPC aliases finalized to latest", atReceipt: receipt, taggedFinal: receipt, untrusted: true, canonical: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stub := &testChain{cfg: fixtureConfig(), block: tt.atReceipt, historic: tt.atAnchor, finalized: tt.taggedFinal, finalizedErr: tt.tagErr}
			stub.cfg.TrustFinalizedTag = !tt.untrusted
			a := newTestAdapter(t, stub)
			canonical, finalized, err := a.RecheckReceiptBlock(t.Context(), uint64(*receipt.Number), receipt.Hash)
			if canonical != tt.canonical || finalized != tt.finalized || (err != nil) != tt.uncertain {
				t.Fatalf("canonical=%t finalized=%t err=%v; want canonical=%t finalized=%t uncertainty=%t",
					canonical, finalized, err, tt.canonical, tt.finalized, tt.uncertain)
			}
		})
	}
}
