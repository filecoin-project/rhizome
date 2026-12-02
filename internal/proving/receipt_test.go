package proving

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

func TestDurableProofActionRoundTrip(t *testing.T) {
	state := expected{
		Version: 1, Kind: Prove, Dataset: 7,
		Schedule: schedule{Activation: 10, Deadline: 30, Challenge: 24, Period: 10, Count: 1, Range: 20, Window: 5},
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
	// Use the original fingerprint encoding to exercise recovery of saved actions.
	var amount [32]byte
	state.CallHash = crypto.Keccak256Hash(fee.FillBytes(amount[:]), call.Data)
	action := &Action{state: state, call: call}
	payload, err := action.PersistedState()
	if err != nil {
		t.Fatal(err)
	}
	restored, err := RestoreAction(action.Key(), payload, call)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Kind() != Prove || restored.Dataset() != 7 || restored.Key() != action.Key() {
		t.Fatalf("restored wrong proof identity: %s, %d, %s", restored.Kind(), restored.Dataset(), restored.Key())
	}
	if !reflect.DeepEqual(restored.state, state) {
		t.Fatalf("restored altered proof preconditions: %+v", restored.state)
	}
	got := restored.Call()
	if !bytes.Equal(got.Data, call.Data) || got.Value != call.Value || got.GasLimit != call.GasLimit {
		t.Fatalf("restored altered verifier call: %+v", got)
	}
}

func TestRestoreActionRejectsMismatchedCall(t *testing.T) {
	state := expected{
		Version: 1, Kind: Advance, Dataset: 7,
		Schedule: schedule{Activation: 10, Deadline: 20, Period: 10}, NextChallenge: 28, NextDeadline: 30,
	}
	call := Call{Data: pdp.PackNextProvingPeriod(uintArg(7), uintArg(28), nil), GasLimit: 100_000_000}
	state.CallHash = callHash(call.Data, call.Value)
	for _, tt := range []struct {
		name   string
		change func(*common.Hash, *expected, *Call)
	}{
		{"different challenge in the same period", func(_ *common.Hash, _ *expected, c *Call) {
			c.Data = pdp.PackNextProvingPeriod(uintArg(7), uintArg(29), nil)
		}},
		{"different value", func(_ *common.Hash, _ *expected, c *Call) { c.Value = uint256.FromUint64(1) }},
		{"different dataset even with a matching fingerprint", func(_ *common.Hash, e *expected, c *Call) {
			c.Data = pdp.PackNextProvingPeriod(uintArg(8), uintArg(28), nil)
			e.CallHash = callHash(c.Data, c.Value)
		}},
		{"different selector even with a matching fingerprint", func(_ *common.Hash, e *expected, c *Call) {
			c.Data = pdp.PackProvePossession(uintArg(7), nil)
			e.CallHash = callHash(c.Data, c.Value)
		}},
		{"wrong semantic key", func(key *common.Hash, _ *expected, _ *Call) { key[0] ^= 1 }},
		{"missing transition precondition", func(_ *common.Hash, e *expected, _ *Call) { e.NextChallenge = 0 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			key, state, call := state.key(), state, call
			tt.change(&key, &state, &call)
			payload, err := json.Marshal(&state)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := RestoreAction(key, payload, call); err == nil {
				t.Fatal("restored an action with mismatched durable data")
			}
		})
	}
}

func TestProofEffectRequiresFeeAndOrderedChallengeEvidence(t *testing.T) {
	verifier := common.HexToAddress("0x1234")
	a := Adapter{cfg: Config{Verifier: verifier}}
	e := expected{Dataset: 7, Schedule: schedule{Challenge: 20, Deadline: 25, Window: 5}, Targets: []target{{Piece: 3, Leaf: 4}}}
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
	e := expected{Dataset: 7, Schedule: schedule{Period: 10}, NextChallenge: 25}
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
