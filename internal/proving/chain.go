package proving

import (
	"bytes"
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/filecoin-project/rhizome/internal/evm"
)

// The pinned PDPVerifier and FWSS dispatcher/view contract signatures.
var contract = mustABI(`[
{"type":"function","name":"dataSetLive","inputs":[{"type":"uint256"}],"outputs":[{"type":"bool"}]},
{"type":"function","name":"getDataSetListener","inputs":[{"type":"uint256"}],"outputs":[{"type":"address"}]},
{"type":"function","name":"getDataSetLeafCount","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"getScheduledRemovals","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256[]"}]},
{"type":"function","name":"getChallengeFinality","inputs":[],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"getNextChallengeEpoch","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"getChallengeRange","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"getRandomness","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"calculateProofFee","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"findPieceIds","inputs":[{"type":"uint256"},{"type":"uint256[]"}],"outputs":[{"type":"tuple[]","components":[{"name":"pieceId","type":"uint256"},{"name":"offset","type":"uint256"}]}]},
{"type":"function","name":"getPieceCid","inputs":[{"type":"uint256"},{"type":"uint256"}],"outputs":[{"type":"tuple","components":[{"name":"data","type":"bytes"}]}]},
{"type":"function","name":"viewContractAddress","inputs":[],"outputs":[{"type":"address"}]},
{"type":"function","name":"getPDPConfig","inputs":[],"outputs":[{"type":"uint64"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"}]},
{"type":"function","name":"provingActivationEpoch","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"provingDeadline","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
{"type":"function","name":"provenThisPeriod","inputs":[{"type":"uint256"}],"outputs":[{"type":"bool"}]},
{"type":"function","name":"provenPeriods","inputs":[{"type":"uint256"},{"type":"uint256"}],"outputs":[{"type":"bool"}]},
{"type":"function","name":"getDataSet","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"address"},{"type":"address"},{"type":"address"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint96"},{"type":"uint96"},{"type":"uint256"}]},
{"type":"function","name":"nextProvingPeriod","inputs":[{"type":"uint256"},{"type":"uint256"},{"type":"bytes"}],"outputs":[]},
{"type":"function","name":"provePossession","inputs":[{"type":"uint256"},{"type":"tuple[]","components":[{"name":"leaf","type":"bytes32"},{"name":"proof","type":"bytes32[]"}]}],"outputs":[]},
{"type":"event","name":"NextProvingPeriod","inputs":[{"type":"uint256","indexed":true},{"type":"uint256"},{"type":"uint256"}]},
{"type":"event","name":"PossessionProven","inputs":[{"type":"uint256","indexed":true},{"type":"tuple[]","components":[{"name":"pieceId","type":"uint256"},{"name":"offset","type":"uint256"}]}]},
{"type":"event","name":"ProofFeePaid","inputs":[{"type":"uint256","indexed":true},{"type":"uint256"}]},
{"type":"event","name":"FaultRecord","inputs":[{"type":"uint256","indexed":true},{"type":"uint256"},{"type":"uint256"}]}
]`)

func mustABI(source string) abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(source))
	if err != nil {
		panic(err)
	}
	return parsed
}

func uintArg(v uint64) *big.Int { return new(big.Int).SetUint64(v) }

func uintValue(v any, name string) (uint64, error) {
	n := v.(*big.Int)
	if !n.IsUint64() {
		return 0, fmt.Errorf("%s exceeds uint64", name)
	}
	return n.Uint64(), nil
}

func unpack(args abi.Arguments, data []byte) ([]any, error) {
	values, err := args.Unpack(data)
	if err != nil {
		return nil, err
	}
	canonical, err := args.Pack(values...)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, data) {
		return nil, errors.New("noncanonical ABI encoding")
	}
	return values, nil
}

type block struct {
	Hash         common.Hash
	Number       *hexutil.Uint64
	Transactions []common.Hash
}

func (a *Adapter) block(ctx context.Context, selector any) (*block, error) {
	var b *block
	if err := a.client.CallContext(ctx, &b, "eth_getBlockByNumber", selector, false); err != nil {
		return nil, fmt.Errorf("read canonical block: %w", err)
	}
	if b != nil && (b.Hash == (common.Hash{}) || b.Number == nil) {
		return nil, errors.New("missing canonical block identity")
	}
	return b, nil
}

func (a *Adapter) latest(ctx context.Context) (evm.View, error) {
	b, err := a.block(ctx, "latest")
	if err != nil {
		return evm.View{}, err
	}
	if b == nil {
		return evm.View{}, errors.New("no canonical head")
	}
	return evm.View{BlockHash: b.Hash, BlockNumber: uint64(*b.Number)}, nil
}

type call struct {
	From  common.Address `json:"from"`
	To    common.Address `json:"to"`
	Data  hexutil.Bytes  `json:"data"`
	Value *hexutil.Big   `json:"value,omitempty"`
	Gas   *hexutil.Uint64 `json:"gas,omitempty"`
}

func (a *Adapter) read(ctx context.Context, view evm.View, target common.Address, name string, args ...any) ([]any, error) {
	reads := []readRequest{{name: name, target: target, args: args}}
	if err := a.readAll(ctx, view, reads); err != nil {
		return nil, err
	}
	return reads[0].values, nil
}

type readRequest struct {
	name   string
	target common.Address
	args   []any
	values []any
}

func (a *Adapter) readAll(ctx context.Context, view evm.View, reads []readRequest) error {
	selector := rpc.BlockNumberOrHashWithHash(view.BlockHash, true)
	raw := make([]hexutil.Bytes, len(reads))
	batch := make([]rpc.BatchElem, len(reads))
	for i, r := range reads {
		data, err := contract.Pack(r.name, r.args...)
		if err != nil {
			return fmt.Errorf("encode %s: %w", r.name, err)
		}
		batch[i] = rpc.BatchElem{Method: "eth_call", Args: []any{call{From: a.cfg.Sender, To: r.target, Data: data}, selector}, Result: &raw[i]}
	}
	if len(batch) == 1 {
		elem := &batch[0]
		elem.Error = a.client.CallContext(ctx, elem.Result, elem.Method, elem.Args...)
	} else if err := a.client.BatchCallContext(ctx, batch); err != nil {
		return fmt.Errorf("read proving contract state: %w", err)
	}
	for i, r := range reads {
		if batch[i].Error != nil {
			return fmt.Errorf("read %s: %w", r.name, batch[i].Error)
		}
		values, err := unpack(contract.Methods[r.name].Outputs, raw[i])
		if err != nil {
			return fmt.Errorf("decode %s: %w", r.name, err)
		}
		reads[i].values = values
	}
	return nil
}

type tipsetCID struct {
	CID string `json:"/"`
}

func (a *Adapter) beacon(ctx context.Context, view evm.View, epoch uint64) (common.Hash, error) {
	// The two RPC surfaces use distinct block identities. Resolve the native
	// key at the pinned EVM height and compare the native digest with the same
	// precompile the verifier calls, executed on the exact EVM hash. The native
	// key (not [] or null) anchors the beacon RPC itself.
	var anchor struct {
		Height *uint64
		Cids   []tipsetCID
	}
	if err := a.client.CallContext(ctx, &anchor, "Filecoin.ChainGetTipSetByHeight", view.BlockNumber, []tipsetCID{}); err != nil {
		return common.Hash{}, fmt.Errorf("read native tipset at epoch %d: %w", view.BlockNumber, err)
	}
	if anchor.Height == nil || *anchor.Height != view.BlockNumber || len(anchor.Cids) != 1 || anchor.Cids[0].CID == "" {
		return common.Hash{}, errors.New("no native anchor at the proving view")
	}
	var digest []byte // Lotus/fvm-anvil gives base64 JSON for a byte slice.
	if err := a.client.CallContext(ctx, &digest, "Filecoin.StateGetRandomnessDigestFromBeacon", epoch, anchor.Cids); err != nil {
		return common.Hash{}, fmt.Errorf("read beacon digest at epoch %d: %w", epoch, err)
	}
	if len(digest) != common.HashLength {
		return common.Hash{}, errors.New("invalid native beacon digest length")
	}
	actual, err := a.read(ctx, view, a.cfg.Verifier, "getRandomness", uintArg(epoch))
	if err != nil {
		return common.Hash{}, err
	}
	seed := common.BytesToHash(digest)
	if common.BigToHash(actual[0].(*big.Int)) != seed {
		return common.Hash{}, errors.New("native beacon digest differs from the pinned verifier seed")
	}
	return seed, nil
}

var cidBase32 = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

func decodeCID(value any) (evm.Piece, error) {
	piece := abi.ConvertType(value, new(struct{ Data []byte })).(*struct{ Data []byte })
	if len(piece.Data) < 39 || len(piece.Data) > 47 {
		return evm.Piece{}, errors.New("verifier does not contain a PieceCIDv2")
	}
	return evm.DecodePieceCID("b" + cidBase32.EncodeToString(piece.Data))
}

const maxFEVMGas = 10_000_000_000

func (a *Adapter) simulate(ctx context.Context, view evm.View, data []byte, value *big.Int, gasLimit uint64) (uint64, error) {
	arg := call{From: a.cfg.Sender, To: a.cfg.Verifier, Data: data, Value: (*hexutil.Big)(value)}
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
