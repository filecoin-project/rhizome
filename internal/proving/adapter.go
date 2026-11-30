// Package proving plans and revalidates PDP verifier work against canonical
// Filecoin state. Callers own durable actions and the sender nonce lane.
package proving

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/evm"
	"github.com/filecoin-project/rhizome/internal/witness"
)

type Config struct {
	Verifier, FWSS, Sender common.Address
	InclusionLead         uint64 // intended number of epochs for inclusion; defaults to one
}

type Adapter struct {
	cfg    Config
	client *rpc.Client
}

func New(cfg Config, client *rpc.Client) (*Adapter, error) {
	if cfg.Verifier == (common.Address{}) || cfg.FWSS == (common.Address{}) || cfg.Sender == (common.Address{}) || client == nil {
		return nil, errors.New("proving requires a verifier, FWSS listener, sender and chain RPC")
	}
	if cfg.InclusionLead == 0 {
		cfg.InclusionLead = 1
	}
	if cfg.InclusionLead > maxFinality {
		return nil, errors.New("proving inclusion lead exceeds verifier maximum challenge delay")
	}
	return &Adapter{cfg: cfg, client: client}, nil
}

type Kind string

const (
	Activate Kind = "activate"
	Advance  Kind = "advance"
	Prove    Kind = "prove"
)

// Source retrieves one Merkle proof per requested leaf in request order.
// pieceID is the on-chain dataset member, not a storage provider's local ID.
type Source func(ctx context.Context, pieceID uint64, piece evm.Piece, leaves []uint64) ([]witness.Proof, error)

type Plan struct {
	Action    *Action
	View      evm.View
	WakeEpoch uint64 // zero means there is no known future readiness epoch
}

type Action struct {
	Kind          Kind
	Key           common.Hash
	ExpectedState []byte
	Calldata      []byte
	Value         *big.Int
	Gas           uint64
	View          evm.View
}

type schedule struct {
	Activation uint64
	Deadline   uint64
	Period     uint64
	Window     uint64
	Count      uint64
	Challenge  uint64
	Range      uint64
}

type datasetState struct {
	schedule
	view                 evm.View
	live, proven, queued bool
	leafCount, end       uint64
}

func (a *Adapter) listenerView(ctx context.Context, view evm.View) (common.Address, error) {
	fields, err := a.read(ctx, view, a.cfg.FWSS, "viewContractAddress")
	if err != nil {
		return common.Address{}, err
	}
	addr := fields[0].(common.Address)
	if addr == (common.Address{}) {
		return common.Address{}, errors.New("FWSS view contract is zero")
	}
	return addr, nil
}

func (a *Adapter) state(ctx context.Context, view evm.View, dataset uint64) (datasetState, error) {
	s := datasetState{view: view}
	id := []any{uintArg(dataset)}
	v := a.cfg.Verifier
	live, err := a.read(ctx, view, v, "dataSetLive", id...)
	if err != nil || !live[0].(bool) {
		return s, err
	}
	route := []readRequest{
		{name: "getDataSetListener", target: v, args: id},
		{name: "getDataSetLeafCount", target: v, args: id},
		{name: "getNextChallengeEpoch", target: v, args: id},
		{name: "getChallengeRange", target: v, args: id},
		{name: "getScheduledRemovals", target: v, args: id},
		{name: "viewContractAddress", target: a.cfg.FWSS},
	}
	if err := a.readAll(ctx, view, route); err != nil {
		return s, err
	}
	if route[0].values[0].(common.Address) != a.cfg.FWSS {
		return s, nil // This dataset no longer has the configured listener.
	}
	s.live = true
	if s.leafCount, err = uintValue(route[1].values[0], "dataset leaf count"); err != nil {
		return s, err
	}
	if s.Challenge, err = uintValue(route[2].values[0], "challenge epoch"); err != nil {
		return s, err
	}
	if s.Range, err = uintValue(route[3].values[0], "challenge range"); err != nil {
		return s, err
	}
	s.queued = len(route[4].values[0].([]*big.Int)) != 0
	listener := route[5].values[0].(common.Address)
	if listener == (common.Address{}) {
		return s, errors.New("FWSS view contract is zero")
	}
	reads := []readRequest{
		{name: "getPDPConfig", target: listener},
		{name: "provingActivationEpoch", target: listener, args: id},
		{name: "provingDeadline", target: listener, args: id},
		{name: "provenThisPeriod", target: listener, args: id},
		{name: "getDataSet", target: listener, args: id},
	}
	if err := a.readAll(ctx, view, reads); err != nil {
		return s, err
	}
	config := reads[0].values
	s.Period = config[0].(uint64)
	if s.Window, err = uintValue(config[1], "proving window"); err != nil {
		return s, err
	}
	if s.Count, err = uintValue(config[2], "challenge count"); err != nil {
		return s, err
	}
	if s.Activation, err = uintValue(reads[1].values[0], "proving activation"); err != nil {
		return s, err
	}
	if s.Deadline, err = uintValue(reads[2].values[0], "proving deadline"); err != nil {
		return s, err
	}
	s.proven = reads[3].values[0].(bool)
	info := reads[4].values
	if info[0].(*big.Int).Sign() == 0 {
		return s, errors.New("live verifier dataset has no FWSS PDP rail")
	}
	if s.end, err = uintValue(info[8], "PDP payment end epoch"); err != nil {
		return s, err
	}
	if s.Period == 0 || s.Window == 0 || s.Window >= s.Period || s.Count == 0 || s.Count > 64 || s.Deadline != 0 && (s.Activation == 0 || s.Deadline <= s.Activation || (s.Deadline-s.Activation)%s.Period != 0) {
		return s, errors.New("invalid or unsupported FWSS proving schedule")
	}
	return s, nil
}

type expected struct {
	Version       uint8
	Dataset       uint64
	Schedule      schedule
	WasProven     bool
	NextChallenge uint64      `json:",omitempty"`
	NextDeadline  uint64      `json:",omitempty"` // zero: first deadline is inclusion + period
	Seed          common.Hash `json:",omitzero"`
	Targets       []target    `json:",omitempty"`
	CallHash      common.Hash
}

func (e expected) key(kind Kind) common.Hash {
	// A transition is identified by its intended period boundary, not by a
	// newly picked challenge or the volatile planning block. For a proof the
	// ordered targets and seed distinguish a replaced round on a fork.
	type identity struct {
		Version     uint8
		Kind        Kind
		Dataset     uint64
		Activation  uint64
		Deadline    uint64
		Challenge   uint64      `json:",omitempty"`
		Range       uint64      `json:",omitempty"`
		Seed        common.Hash `json:",omitzero"`
		Targets     []target    `json:",omitempty"`
	}
	i := identity{Version: e.Version, Kind: kind, Dataset: e.Dataset, Activation: e.Schedule.Activation, Deadline: e.NextDeadline}
	if kind == Prove {
		i.Deadline, i.Challenge, i.Range = e.Schedule.Deadline, e.Schedule.Challenge, e.Schedule.Range
		i.Seed, i.Targets = e.Seed, e.Targets
	}
	encoded, _ := json.Marshal(i) // fixed fields only; no user-provided marshalers
	return crypto.Keccak256Hash([]byte("rhizome:pdp:action:"), encoded)
}

func callHash(calldata []byte, value *big.Int) common.Hash {
	var amount [32]byte
	return crypto.Keccak256Hash(value.FillBytes(amount[:]), calldata)
}

func decodeAction(action Action) (expected, error) {
	var e expected
	if err := json.Unmarshal(action.ExpectedState, &e); err != nil {
		return e, fmt.Errorf("decode proving action state: %w", err)
	}
	method := "nextProvingPeriod"
	switch action.Kind {
	case Prove:
		method = "provePossession"
		if e.Schedule.Count == 0 || uint64(len(e.Targets)) != e.Schedule.Count || e.Schedule.Period == 0 || e.Schedule.Deadline <= e.Schedule.Activation {
			return e, errors.New("invalid persisted proof context")
		}
	case Activate, Advance:
		if e.NextChallenge == 0 || e.Schedule.Period == 0 {
			return e, errors.New("invalid persisted transition context")
		}
	default:
		return e, errors.New("unknown proving action kind")
	}
	if e.Version != 1 || e.Dataset == 0 || len(action.Calldata) < 36 || !bytes.HasPrefix(action.Calldata, contract.Methods[method].ID) ||
		!bytes.Equal(action.Calldata[4:36], common.LeftPadBytes(uintArg(e.Dataset).Bytes(), 32)) || action.Value == nil || action.Value.Sign() < 0 || action.Value.BitLen() > 256 ||
		e.CallHash != callHash(action.Calldata, action.Value) || e.key(action.Kind) != action.Key {
		return e, errors.New("invalid persisted proving action identity")
	}
	return e, nil
}

func (a *Adapter) Plan(ctx context.Context, dataset uint64, source Source) (Plan, error) {
	if dataset == 0 {
		return Plan{}, errors.New("a verifier dataset ID is required")
	}
	view, err := a.latest(ctx)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{View: view}
	s, err := a.state(ctx, view, dataset)
	if err != nil {
		return plan, err
	}
	head := view.BlockNumber
	if !s.live || s.leafCount == 0 || s.end != 0 && head >= s.end {
		return plan, nil
	}
	e := expected{Version: 1, Dataset: dataset, Schedule: s.schedule, WasProven: s.proven}
	if s.Deadline != 0 && !s.proven && s.Challenge != 0 && head <= s.Deadline {
		if s.Range == 0 {
			return plan, errors.New("scheduled challenge has no challenge range")
		}
		start, end := s.proofWindow()
		if head < start && start < end && a.cfg.InclusionLead <= end-start {
			plan.WakeEpoch = start
			return plan, nil
		}
		if head < start || head >= end || a.cfg.InclusionLead > end-head {
			// Never replace an unproven, open period based on a prediction.
			if s.end == 0 || s.end > s.Deadline {
				plan.WakeEpoch = add(s.Deadline, 1)
			}
			return plan, nil
		}
		plan.Action, err = a.planProof(ctx, s, e, source)
		return plan, err
	}
	if s.queued {
		return plan, nil // A removal drain is required before further transitions.
	}
	kind := Advance
	if s.Deadline == 0 {
		kind = Activate
	}
	finality, err := a.finality(ctx, view)
	if err != nil {
		return plan, err
	}
	challenge, deadline, wake, err := s.chooseTransition(finality, a.cfg.InclusionLead)
	if err != nil || wake != 0 {
		plan.WakeEpoch = wake
		return plan, err
	}
	if challenge == 0 {
		return plan, nil
	}
	e.NextChallenge, e.NextDeadline = challenge, deadline
	data, err := contract.Pack("nextProvingPeriod", uintArg(dataset), uintArg(challenge), []byte{})
	if err != nil {
		return plan, err
	}
	plan.Action, err = a.preflight(ctx, kind, e, view, data, new(big.Int))
	return plan, err
}

func (a *Adapter) preflight(ctx context.Context, kind Kind, e expected, view evm.View, calldata []byte, value *big.Int) (*Action, error) {
	gas, err := a.simulate(ctx, view, calldata, value, 0)
	if err != nil {
		return nil, err
	}
	e.CallHash = callHash(calldata, value)
	encoded, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	return &Action{Kind: kind, Key: e.key(kind), ExpectedState: encoded, Calldata: calldata, Value: value, Gas: gas, View: view}, nil
}

// Check verifies that exactly the retained action can still be sent. A false
// result is positive evidence of obsolescence, not an RPC or simulation error.
func (a *Adapter) Check(ctx context.Context, action Action) (bool, error) {
	e, err := decodeAction(action)
	if err != nil {
		return false, err
	}
	if action.Gas == 0 || action.Gas > maxFEVMGas {
		return false, errors.New("invalid persisted proving gas limit")
	}
	view, err := a.latest(ctx)
	if err != nil {
		return false, err
	}
	s, err := a.state(ctx, view, e.Dataset)
	if err != nil || !s.live || s.leafCount == 0 || s.end != 0 && view.BlockNumber >= s.end || s.schedule != e.Schedule {
		return false, err
	}
	if action.Kind == Prove {
		start, end := s.proofWindow()
		if s.proven || view.BlockNumber >= end {
			return false, nil
		}
		if view.BlockNumber < start {
			return false, errors.New("proving action is temporarily before the usable challenge window")
		}
		seed, targets, _, err := a.challenge(ctx, s, e.Dataset)
		if err != nil || seed != e.Seed || !sameTargets(targets, e.Targets) {
			return false, err
		}
		fee, err := a.proofFee(ctx, view, e.Dataset)
		if err != nil || action.Value.Cmp(fee) < 0 {
			return false, err
		}
	} else {
		if s.queued || s.proven != e.WasProven || s.Deadline != 0 && !s.proven && s.Challenge != 0 && view.BlockNumber <= s.Deadline {
			return false, nil
		}
		finality, err := a.finality(ctx, view)
		if err != nil {
			return false, err
		}
		if valid, err := s.checkTransition(e, finality); !valid || err != nil {
			return false, err
		}
	}
	_, err = a.simulate(ctx, view, action.Calldata, action.Value, action.Gas)
	return err == nil, err
}

func (a *Adapter) finality(ctx context.Context, view evm.View) (uint64, error) {
	values, err := a.read(ctx, view, a.cfg.Verifier, "getChallengeFinality")
	if err != nil {
		return 0, err
	}
	finality, err := uintValue(values[0], "challenge finality")
	if err != nil || finality > maxFinality {
		return 0, errors.New("invalid verifier challenge finality")
	}
	return finality, nil
}

func (a *Adapter) proofFee(ctx context.Context, view evm.View, dataset uint64) (*big.Int, error) {
	value, err := a.read(ctx, view, a.cfg.Verifier, "calculateProofFee", uintArg(dataset))
	if err != nil {
		return nil, err
	}
	return value[0].(*big.Int), nil
}
