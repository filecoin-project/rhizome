// Package chainevidence verifies wire evidence common to the chain adapters.
package chainevidence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
)

type Block struct {
	Hash         common.Hash     `json:"hash"`
	ParentHash   common.Hash     `json:"parentHash"`
	Number       *hexutil.Uint64 `json:"number"`
	Transactions []common.Hash   `json:"transactions"`
}

func ReadBlock(ctx context.Context, client *rpc.Client, selector any) (*Block, error) {
	var b *Block
	if err := client.CallContext(ctx, &b, "eth_getBlockByNumber", selector, false); err != nil {
		return nil, err
	}
	if b != nil && (b.Number == nil || b.Hash == (common.Hash{})) {
		return nil, errors.New("invalid block identity")
	}
	return b, nil
}

// CanonicalBlock returns nil for a missing or orphaned block. A response at
// the wrong height is malformed even if its hash also differs.
func CanonicalBlock(ctx context.Context, client *rpc.Client, number uint64, hash common.Hash) (*Block, error) {
	b, err := ReadBlock(ctx, client, hexutil.Uint64(number))
	if err != nil || b == nil {
		return nil, err
	}
	if uint64(*b.Number) != number {
		return nil, errors.New("block has the wrong height")
	}
	if b.Hash != hash {
		return nil, nil
	}
	return b, nil
}

func (b *Block) HasTransaction(index uint64, hash common.Hash) bool {
	return index < uint64(len(b.Transactions)) && b.Transactions[index] == hash
}

type Receipt struct {
	View
	Logs    []*types.Log
	Success bool
	hash    common.Hash
	index   uint64
}

// ReadReceipt verifies the RPC evidence for a locally verified signed attempt.
func ReadReceipt(ctx context.Context, client *rpc.Client, hash common.Hash, sender, target common.Address) (*Receipt, error) {
	var wire *struct {
		Status, BlockNumber        *hexutil.Uint64
		Index                      *hexutil.Uint64 `json:"transactionIndex"`
		From, To                   *common.Address
		TransactionHash, BlockHash common.Hash
		Logs                       []*types.Log
	}
	if err := client.CallContext(ctx, &wire, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("read transaction receipt: %w", err)
	}
	if wire == nil {
		return nil, nil
	}
	if wire.Status == nil || uint64(*wire.Status) > types.ReceiptStatusSuccessful ||
		wire.BlockNumber == nil || wire.Index == nil || wire.TransactionHash != hash ||
		wire.BlockHash == (common.Hash{}) || wire.From == nil || *wire.From != sender ||
		wire.To == nil || *wire.To != target || wire.Logs == nil {
		return nil, errors.New("invalid transaction receipt identity")
	}
	r := &Receipt{View: View{BlockHash: wire.BlockHash, BlockNumber: uint64(*wire.BlockNumber)},
		Logs: wire.Logs, Success: uint64(*wire.Status) == types.ReceiptStatusSuccessful,
		hash: hash, index: uint64(*wire.Index)}
	ok, err := r.Canonical(ctx, client)
	if err != nil || !ok {
		return nil, err
	}
	if !r.Success && len(r.Logs) != 0 {
		return nil, errors.New("reverted receipt contains logs")
	}
	sequence := LogSequence{TxHash: hash, BlockHash: r.BlockHash, BlockNumber: r.BlockNumber, TxIndex: r.index}
	for _, log := range r.Logs {
		if !sequence.Accept(log) {
			return nil, errors.New("invalid receipt log position")
		}
	}
	return r, nil
}

// Canonical fences any additional historical reads against the same inclusion.
func (r *Receipt) Canonical(ctx context.Context, client *rpc.Client) (bool, error) {
	block, err := CanonicalBlock(ctx, client, r.BlockNumber, r.BlockHash)
	if err != nil {
		return false, fmt.Errorf("read receipt block %d: %w", r.BlockNumber, err)
	}
	if block == nil {
		return false, nil
	}
	if !block.HasTransaction(r.index, r.hash) {
		return false, errors.New("transaction is not at its reported index in the canonical block")
	}
	return true, nil
}

// LogSequence checks that a receipt's logs belong to that receipt and have
// strictly increasing block-wide indices, which need not start at zero.
type LogSequence struct {
	TxHash, BlockHash    common.Hash
	BlockNumber, TxIndex uint64
	lastIndex            uint
	seen                 bool
}

func (s *LogSequence) Accept(log *types.Log) bool {
	if log == nil || log.Removed || log.TxHash != s.TxHash || log.BlockHash != s.BlockHash || log.BlockNumber != s.BlockNumber || uint64(log.TxIndex) != s.TxIndex || s.seen && log.Index <= s.lastIndex {
		return false
	}
	s.lastIndex, s.seen = log.Index, true
	return true
}

func MustABI(source string) abi.ABI {
	parsed, err := abi.JSON(strings.NewReader(source))
	if err != nil {
		panic(err)
	}
	return parsed
}

func MustArguments(kinds ...string) abi.Arguments {
	args := make(abi.Arguments, len(kinds))
	for i, kind := range kinds {
		typ, err := abi.NewType(kind, "", nil)
		if err != nil {
			panic(err)
		}
		args[i].Type = typ
	}
	return args
}

// UnpackCanonical rejects offset aliases, ignored tails, and nonzero padding.
func UnpackCanonical(args abi.Arguments, data []byte) ([]any, error) {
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
