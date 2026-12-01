package chainevidence

import (
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

type ReadCall struct {
	From common.Address `json:"from,omitzero"`
	To   common.Address `json:"to"`
	Data hexutil.Bytes  `json:"data"`
}

// ReadContract executes generated calldata in the specified canonical view.
func ReadContract[T any](ctx context.Context, client *rpc.Client, block common.Hash, call ReadCall, unpack func([]byte) (T, error)) (T, error) {
	var raw hexutil.Bytes
	if err := client.CallContext(ctx, &raw, "eth_call", call, rpc.BlockNumberOrHashWithHash(block, true)); err != nil {
		var zero T
		return zero, fmt.Errorf("read contract %s: %w", call.To, err)
	}
	out, err := unpack(raw)
	if err != nil {
		return out, fmt.Errorf("decode contract %s response: %w", call.To, err)
	}
	return out, nil
}
