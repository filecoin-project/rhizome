package proving

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"sync/atomic"
	"testing"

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

func TestDurableProofActionRoundTrip(t *testing.T) {
	state := expected{
		Kind: Prove, Dataset: 7,
		Schedule: schedule{Activation: 10, Deadline: 30, Challenge: 26, Period: 10, Count: 1, Range: 20, Window: 5},
		Seed:     common.HexToHash("0xbeef"),
		Targets:  []target{{Piece: 3, Leaf: 4, CID: common.HexToHash("0xcafe")}},
	}
	fee := new(big.Int).Lsh(uintArg(2), 128)
	value, ok := uint256.FromBig(fee)
	if !ok {
		t.Fatal("invalid fixture fee")
	}
	call := Call{
		Data:     pdp.PackProvePossession(uintArg(state.Dataset), []contractevents.IPDPTypesProof{{Leaf: [32]byte{1}}}),
		Value:    value,
		GasLimit: 100_000_000,
	}
	action := &Action{state: state, call: call}
	payload, err := action.PersistedState()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreAction(payload, call)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored.state, state) {
		t.Fatalf("restored altered proof preconditions: %+v", restored.state)
	}
	got := restored.Call()
	if !bytes.Equal(got.Data, call.Data) || got.Value != call.Value || got.GasLimit != call.GasLimit {
		t.Fatalf("restored altered verifier call: %+v", got)
	}
}

func TestRestoreActionRejectsMismatchedCallOrContext(t *testing.T) {
	state := expected{
		Kind: Prove, Dataset: 7,
		Schedule: schedule{Activation: 10, Deadline: 20, Challenge: 16, Period: 10, Count: 1, Range: 20, Window: 5},
		Targets:  []target{{Piece: 3, Leaf: 4}},
	}
	id := uintArg(state.Dataset)
	prove := func(count uint64) []byte {
		return pdp.PackProvePossession(id, make([]contractevents.IPDPTypesProof, count))
	}
	call := Call{Data: prove(1), GasLimit: 100_000_000}
	advance := func(e *expected, c *Call) {
		e.Kind, e.NextChallenge, e.NextDeadline = Advance, 28, 30
		e.Targets = nil
		c.Data = pdp.PackNextProvingPeriod(id, uintArg(e.NextChallenge), nil)
	}
	for _, tt := range []struct {
		name   string
		change func(*expected, *Call)
	}{
		{"different dataset", func(_ *expected, c *Call) {
			c.Data = pdp.PackProvePossession(uintArg(8), []contractevents.IPDPTypesProof{{}})
		}},
		{"different selector", func(_ *expected, c *Call) {
			c.Data = pdp.PackNextProvingPeriod(id, uintArg(28), nil)
		}},
		{"missing transition precondition", func(e *expected, c *Call) {
			advance(e, c)
			e.NextChallenge = 0
		}},
		{"missing proof targets", func(e *expected, _ *Call) { e.Targets = nil }},
		{"missing proof challenge", func(e *expected, _ *Call) { e.Schedule.Challenge = 0 }},
		{"zero proof range", func(e *expected, _ *Call) { e.Schedule.Range = 0 }},
		{"excess proof count", func(e *expected, c *Call) {
			e.Schedule.Count = 65
			e.Targets = make([]target, e.Schedule.Count)
			c.Data = prove(e.Schedule.Count)
		}},
		{"invalid transition window", func(e *expected, c *Call) {
			advance(e, c)
			e.Schedule.Window = e.Schedule.Period
		}},
		{"deadline shorter than one period", func(e *expected, _ *Call) {
			e.Schedule.Deadline = e.Schedule.Activation + e.Schedule.Window
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state, call := state, call
			tt.change(&state, &call)
			payload, err := json.Marshal(&state)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := RestoreAction(payload, call); err == nil {
				t.Fatal("restored an action with mismatched durable data")
			}
		})
	}
}

func TestProofEffectRequiresFeeAndOrderedChallengeEvidence(t *testing.T) {
	verifier := common.HexToAddress("0x1234")
	a := Adapter{cfg: Config{Verifier: verifier}}
	e := expected{
		Kind: Prove, Dataset: 7,
		Schedule: schedule{Activation: 15, Deadline: 25, Challenge: 20, Period: 10, Count: 1, Range: 20, Window: 5},
		Targets:  []target{{Piece: 3, Leaf: 4}},
	}
	// Even matching evidence must not resolve the action outside the saved window.
	view := evm.View{BlockNumber: 26}
	set := common.BigToHash(uintArg(e.Dataset))
	fee := contractevents.PDPProofFeePaid
	proof := contractevents.PDPPossessionProven
	feeData, err := fee.Inputs.NonIndexed().Pack(uintArg(2))
	if err != nil {
		t.Fatal(err)
	}
	proofData, err := proof.Inputs.NonIndexed().Pack([]contractevents.IPDPTypesPieceIdAndOffset{{PieceId: uintArg(3), Offset: uintArg(4)}})
	if err != nil {
		t.Fatal(err)
	}
	logs := []*types.Log{
		{Address: verifier, Topics: []common.Hash{fee.ID, set}, Data: feeData},
		{Address: verifier, Topics: []common.Hash{proof.ID, set}, Data: proofData},
	}
	value := uint256.FromUint64(2)
	if applied, err := a.proofEffect(t.Context(), view, e, value, logs); applied || err != nil {
		t.Fatalf("out-of-window proof should be unresolved: %t, %v", applied, err)
	}
	if applied, err := a.proofEffect(t.Context(), view, e, uint256.FromUint64(1), logs); applied || err == nil {
		t.Fatalf("accepted a fee greater than the saved call value: %t, %v", applied, err)
	}
	if applied, err := a.proofEffect(t.Context(), view, e, value, []*types.Log{logs[1], logs[0]}); applied || err == nil {
		t.Fatalf("accepted a proof event before its fee event: %t, %v", applied, err)
	}
	logs[1].Data = nil
	if applied, err := a.proofEffect(t.Context(), view, e, value, logs); applied || err == nil {
		t.Fatalf("accepted a proof event with missing challenge data: %t, %v", applied, err)
	}
}

func TestTransitionEffectReadsPinnedSchedule(t *testing.T) {
	cfg := Config{Verifier: common.HexToAddress("0x1"), FWSS: common.HexToAddress("0x2"), Sender: common.HexToAddress("0x3")}
	listener := common.HexToAddress("0x4")
	view := evm.View{BlockHash: common.HexToHash("0xbeef"), BlockNumber: 20}
	e := expected{Kind: Activate, Dataset: 7, Schedule: schedule{Period: 10, Window: 5, Count: 1}, NextChallenge: 25}
	id := uintArg(e.Dataset)
	event := contractevents.PDPNextProvingPeriod
	data, err := event.Inputs.NonIndexed().Pack(uintArg(e.NextChallenge), uintArg(1))
	if err != nil {
		t.Fatal(err)
	}
	logs := []*types.Log{{Address: cfg.Verifier, Topics: []common.Hash{event.ID, common.BigToHash(id)}, Data: data}}

	for _, tt := range []struct {
		name        string
		deadline    hexutil.Bytes
		wantApplied bool
		wantError   bool
	}{
		{"matching schedule", common.BigToHash(uintArg(30)).Bytes(), true, false},
		{"different deadline", common.BigToHash(uintArg(31)).Bytes(), false, false},
		{"truncated deadline", hexutil.Bytes{30}, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			responses := map[string]hexutil.Bytes{
				string(cfg.FWSS[:]) + string(fwss.PackViewContractAddress()):          common.BytesToHash(listener[:]).Bytes(),
				string(listener[:]) + string(fwssView.PackProvingActivationEpoch(id)): common.BigToHash(uintArg(20)).Bytes(),
				string(listener[:]) + string(fwssView.PackProvingDeadline(id)):        tt.deadline,
				string(cfg.Verifier[:]) + string(pdp.PackGetNextChallengeEpoch(id)):   common.BigToHash(uintArg(25)).Bytes(),
			}
			server := rpc.NewServer()
			defer server.Stop()
			if err := server.RegisterName("eth", &transitionReadRPC{cfg.Sender, view.BlockHash, responses}); err != nil {
				t.Fatal(err)
			}
			conn := rpc.DialInProc(server)
			defer conn.Close()
			a := Adapter{cfg: cfg, client: conn}
			applied, err := a.transitionEffect(t.Context(), view, e, logs)
			if applied != tt.wantApplied || (err != nil) != tt.wantError {
				t.Fatalf("transition effect = %t, %v; want applied=%t, error=%t", applied, err, tt.wantApplied, tt.wantError)
			}
		})
	}
}

func TestBeaconUsesPinnedVerifier(t *testing.T) {
	cfg := Config{Verifier: common.HexToAddress("0x1"), Sender: common.HexToAddress("0x3")}
	view := evm.View{BlockHash: common.HexToHash("0xbeef"), BlockNumber: 20}
	seed := common.HexToHash("0xdead")
	call := pdp.PackGetRandomness(uintArg(19))
	a := Adapter{cfg: cfg, client: dialProofRPC(t, &transitionReadRPC{cfg.Sender, view.BlockHash,
		map[string]hexutil.Bytes{string(cfg.Verifier[:]) + string(call): seed.Bytes()}})}
	if got, err := a.beacon(t.Context(), view, 19); err != nil || got != seed {
		t.Fatalf("beacon = %s, %v; want %s", got, err, seed)
	}
}

func TestProofReceiptConsumesNonceWithoutSuccessOnReplacementCreation(t *testing.T) {
	key, err := crypto.HexToECDSA("1111111111111111111111111111111111111111111111111111111111111111")
	requireProofError(t, err)
	cfg := Config{Verifier: common.HexToAddress("0x1"), FWSS: common.HexToAddress("0x2"), Sender: crypto.PubkeyToAddress(key.PublicKey)}
	listener := common.HexToAddress("0x4")
	view := evm.View{BlockHash: common.HexToHash("0xbeef"), BlockNumber: 20}
	e := expected{Kind: Activate, Dataset: 7, Schedule: schedule{Period: 10, Window: 5, Count: 1}, NextChallenge: 25}
	id := uintArg(e.Dataset)
	call := Call{Data: pdp.PackNextProvingPeriod(id, uintArg(e.NextChallenge), nil)}
	const chainID, nonce = 314, 12
	tx, err := types.SignNewTx(key, types.NewLondonSigner(uintArg(chainID)), &types.DynamicFeeTx{
		ChainID: uintArg(chainID), Nonce: nonce, To: &cfg.Verifier, Gas: 100_000, GasTipCap: uintArg(1), GasFeeCap: uintArg(2), Data: call.Data,
	})
	requireProofError(t, err)
	raw, err := tx.MarshalBinary()
	requireProofError(t, err)
	attempt := evm.Signed{Hash: tx.Hash(), Raw: raw}
	event := contractevents.PDPNextProvingPeriod
	data, err := event.Inputs.NonIndexed().Pack(uintArg(e.NextChallenge), uintArg(1))
	requireProofError(t, err)
	log := &types.Log{Address: cfg.Verifier, Topics: []common.Hash{event.ID, common.BigToHash(id)}, Data: data,
		TxHash: tx.Hash(), BlockHash: view.BlockHash, BlockNumber: view.BlockNumber}
	height := hexutil.Uint64(view.BlockNumber)
	stub := proofReceiptRPC{
		transitionReadRPC: transitionReadRPC{cfg.Sender, view.BlockHash, map[string]hexutil.Bytes{
			string(cfg.FWSS[:]) + string(fwss.PackViewContractAddress()):          common.BytesToHash(listener[:]).Bytes(),
			string(listener[:]) + string(fwssView.PackProvingActivationEpoch(id)): common.BigToHash(uintArg(20)).Bytes(),
			string(listener[:]) + string(fwssView.PackProvingDeadline(id)):        common.BigToHash(uintArg(30)).Bytes(),
			string(cfg.Verifier[:]) + string(pdp.PackGetNextChallengeEpoch(id)):   common.BigToHash(uintArg(e.NextChallenge)).Bytes(),
		}},
		block: chainevidence.Block{Hash: view.BlockHash, Number: &height, Transactions: []common.Hash{tx.Hash()}},
		receipt: map[string]any{"transactionHash": tx.Hash(), "transactionIndex": "0x0",
			"status": "0x1", "from": cfg.Sender, "to": cfg.Verifier, "blockHash": view.BlockHash,
			"blockNumber": height, "logs": []*types.Log{log}},
	}
	creationHash := common.HexToHash("0xcafe")
	creation := clientservice.DatasetIncarnation{VerifierDatasetID: e.Dataset, CreationBlock: 8, CreationHash: creationHash.Hex()}
	for _, tt := range []struct {
		name       string
		parentHash common.Hash
		fork       bool
		wantEffect bool
	}{
		{"original creation", creationHash, false, true},
		{"reused numeric dataset", common.HexToHash("0xdead"), false, false},
		{"unavailable creation lineage", common.Hash{}, false, false},
		{"fork after historical effects", creationHash, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			eth := stub
			eth.block.ParentHash = tt.parentHash
			eth.parent = proofBlock(creation.CreationBlock, tt.parentHash, common.Hash{})
			if tt.fork {
				eth.fork = new(atomic.Bool)
			}
			a := Adapter{cfg: cfg, client: dialProofRPC(t, &eth)}
			got, err := a.Receipt(t.Context(), attempt, chainID, nonce, &Action{state: e, call: call}, creation)
			if tt.fork {
				if got != nil || err != nil || !eth.fork.Load() {
					t.Fatalf("fork after historical effects did not leave inclusion unresolved: %+v, %v", got, err)
				}
				return
			}
			if tt.parentHash == (common.Hash{}) {
				if got != nil || err == nil {
					t.Fatalf("unproven lineage resolved the nonce: %+v, %v", got, err)
				}
				return
			}
			if err != nil || got == nil || got.Success != tt.wantEffect || got.BlockNumber != view.BlockNumber || got.BlockHash != view.BlockHash {
				t.Fatalf("receipt did not preserve inclusion separately from effect: %+v, %v", got, err)
			}
			if !tt.wantEffect {
				action, err := a.Plan(t.Context(), creation, nil)
				if err != nil || action != nil {
					t.Fatalf("planned on unrelated creation: %+v, %v", action, err)
				}
			}
		})
	}
}

type proofReceiptRPC struct {
	transitionReadRPC
	block, parent chainevidence.Block
	receipt       map[string]any
	fork          *atomic.Bool
}

func (s *proofReceiptRPC) GetBlockByNumber(at string, full bool) (chainevidence.Block, error) {
	if full || (at != "latest" && at != hexutil.EncodeUint64(uint64(*s.block.Number))) {
		return chainevidence.Block{}, errors.New("unexpected proving block")
	}
	b := s.block
	if s.fork != nil && s.fork.Load() {
		b.Hash = common.HexToHash("0xffff")
	}
	return b, nil
}

func (s *proofReceiptRPC) Call(call chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if s.fork != nil {
		s.fork.Store(true)
	}
	return s.transitionReadRPC.Call(call, at)
}

func (s *proofReceiptRPC) GetBlockByHash(hash common.Hash, full bool) (*chainevidence.Block, error) {
	if !full && hash == s.parent.Hash {
		return &s.parent, nil
	}
	return nil, errors.New("unexpected proof parent")
}

func (s *proofReceiptRPC) GetTransactionReceipt(hash common.Hash) map[string]any {
	if hash == s.block.Transactions[0] {
		return s.receipt
	}
	return nil
}

func proofBlock(height uint64, hash, parent common.Hash) chainevidence.Block {
	number := hexutil.Uint64(height)
	return chainevidence.Block{Hash: hash, ParentHash: parent, Number: &number}
}

func dialProofRPC(t *testing.T, eth any) *rpc.Client {
	t.Helper()
	server := rpc.NewServer()
	t.Cleanup(server.Stop)
	requireProofError(t, server.RegisterName("eth", eth))
	conn := rpc.DialInProc(server)
	t.Cleanup(conn.Close)
	return conn
}

type transitionReadRPC struct {
	sender    common.Address
	block     common.Hash
	responses map[string]hexutil.Bytes
}

func (s *transitionReadRPC) Call(call chainevidence.ReadCall, at rpc.BlockNumberOrHash) (hexutil.Bytes, error) {
	if at.BlockHash == nil || *at.BlockHash != s.block || !at.RequireCanonical || call.From != s.sender {
		return nil, errors.New("read did not use the canonical receipt view")
	}
	result, ok := s.responses[string(call.To[:])+string(call.Data)]
	if !ok {
		return nil, errors.New("unexpected contract read")
	}
	return result, nil
}
