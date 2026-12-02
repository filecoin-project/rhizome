package proving

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/platform/evm"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

var pdp, fwss, fwssView = contractevents.PDP, contractevents.FWSS, contractevents.FWSSView

func uintArg(v uint64) *big.Int { return new(big.Int).SetUint64(v) }

func uintValue(n *big.Int, name string) (uint64, error) {
	if !n.IsUint64() {
		return 0, fmt.Errorf("%s exceeds uint64", name)
	}
	return n.Uint64(), nil
}

func (a *Adapter) latest(ctx context.Context) (evm.View, error) {
	b, err := chainevidence.ReadBlock(ctx, a.client, "latest")
	if err != nil {
		return evm.View{}, fmt.Errorf("read canonical head: %w", err)
	}
	if b == nil {
		return evm.View{}, errors.New("no canonical head")
	}
	return evm.View{BlockHash: b.Hash, BlockNumber: uint64(*b.Number)}, nil
}

type call struct {
	From  common.Address  `json:"from"`
	To    common.Address  `json:"to"`
	Data  hexutil.Bytes   `json:"data"`
	Value *hexutil.Big    `json:"value,omitempty"`
	Gas   *hexutil.Uint64 `json:"gas,omitempty"`
}

func readAt[T any](ctx context.Context, a *Adapter, view evm.View, to common.Address, data []byte, unpack func([]byte) (T, error)) (T, error) {
	return chainevidence.ReadContract(ctx, a.client, view.BlockHash, chainevidence.ReadCall{From: a.cfg.Sender, To: to, Data: data}, unpack)
}

type readRequest struct {
	target common.Address
	data   []byte
	decode func([]byte) error
}

func readInto[T any](target common.Address, data []byte, unpack func([]byte) (T, error), dst *T) readRequest {
	return readRequest{target, data, func(raw []byte) error {
		var err error
		*dst, err = unpack(raw)
		return err
	}}
}

func (a *Adapter) readAll(ctx context.Context, view evm.View, reads []readRequest) error {
	selector := rpc.BlockNumberOrHashWithHash(view.BlockHash, true)
	raw := make([]hexutil.Bytes, len(reads))
	batch := make([]rpc.BatchElem, len(reads))
	for i, r := range reads {
		batch[i] = rpc.BatchElem{Method: "eth_call", Args: []any{chainevidence.ReadCall{From: a.cfg.Sender, To: r.target, Data: r.data}, selector}, Result: &raw[i]}
	}
	if len(batch) == 1 {
		elem := &batch[0]
		elem.Error = a.client.CallContext(ctx, elem.Result, elem.Method, elem.Args...)
	} else if err := a.client.BatchCallContext(ctx, batch); err != nil {
		return fmt.Errorf("read proving contract state: %w", err)
	}
	for i, r := range reads {
		if batch[i].Error != nil {
			return fmt.Errorf("read contract %s [%x]: %w", r.target, r.data[:4], batch[i].Error)
		}
		if err := r.decode(raw[i]); err != nil {
			return fmt.Errorf("decode contract %s [%x] response: %w", r.target, r.data[:4], err)
		}
	}
	return nil
}

func (a *Adapter) beacon(ctx context.Context, view evm.View, epoch uint64) (common.Hash, error) {
	// The verifier reads the same beacon value during proof execution.
	seed, err := readAt(ctx, a, view, a.cfg.Verifier, pdp.PackGetRandomness(uintArg(epoch)), pdp.UnpackGetRandomness)
	if err != nil {
		return common.Hash{}, err
	}
	return common.BigToHash(seed), nil
}

const maxFEVMGas = 10_000_000_000

func (a *Adapter) simulate(ctx context.Context, view evm.View, data []byte, value uint256.Int, gasLimit uint64) (uint64, error) {
	arg := call{From: a.cfg.Sender, To: a.cfg.Verifier, Data: data, Value: (*hexutil.Big)(value.Big())}
	if gasLimit != 0 {
		limit := hexutil.Uint64(gasLimit)
		arg.Gas = &limit
	}
	selector := rpc.BlockNumberOrHashWithHash(view.BlockHash, true)
	var output hexutil.Bytes
	if err := a.client.CallContext(ctx, &output, "eth_call", arg, selector); err != nil {
		return 0, fmt.Errorf("simulate proving transaction: %w", err)
	}
	if len(output) != 0 {
		return 0, errors.New("unexpected proving transaction simulation output")
	}
	if gasLimit != 0 {
		return gasLimit, nil
	}
	return a.estimate(ctx, arg, selector)
}

func (a *Adapter) estimate(ctx context.Context, arg call, selector rpc.BlockNumberOrHash) (uint64, error) {
	var gas hexutil.Uint64
	if err := a.client.CallContext(ctx, &gas, "eth_estimateGas", arg, selector); err != nil {
		return 0, fmt.Errorf("estimate verifier transaction gas: %w", err)
	}
	if gas == 0 || gas > maxFEVMGas {
		return 0, errors.New("invalid verifier transaction gas estimate")
	}
	return uint64(gas), nil
}
