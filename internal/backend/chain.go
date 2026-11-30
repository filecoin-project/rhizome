package backend

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
)

var verifierABI = mustABI(`[
 {"type":"function","name":"createDataSet","inputs":[{"type":"address"},{"type":"bytes"}]},
 {"type":"function","name":"addPieces","inputs":[{"type":"uint256"},{"type":"address"},{"type":"tuple[]","components":[{"name":"data","type":"bytes"}]},{"type":"bytes"}]},
 {"type":"function","name":"getDataSetListener","inputs":[{"type":"uint256"}],"outputs":[{"type":"address"}]},
 {"type":"function","name":"FIL_CLEANUP_DEPOSIT","inputs":[],"outputs":[{"type":"uint256"}]},
 {"type":"event","name":"DataSetCreated","inputs":[{"type":"uint256","indexed":true},{"type":"address","indexed":true}]},
 {"type":"event","name":"PiecesAdded","inputs":[{"type":"uint256","indexed":true},{"type":"uint256[]"},{"type":"tuple[]","components":[{"name":"data","type":"bytes"}]}]},
 {"type":"event","name":"PiecesAddedV2","inputs":[{"type":"uint256","indexed":true},{"type":"uint256"},{"type":"tuple[]","components":[{"name":"header","type":"bytes32"},{"name":"root","type":"bytes32"}]}]}
]`)

var fwssABI = mustABI(`[
 {"type":"function","name":"clientNonces","inputs":[{"type":"address"},{"type":"uint256"}],"outputs":[{"type":"uint256"}]},
 {"type":"function","name":"getDataSet","inputs":[{"type":"uint256"}],"outputs":[{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"address"},{"type":"address"},{"type":"address"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"uint96"},{"type":"uint96"},{"type":"uint256"}]},
 {"type":"event","name":"DataSetCreated","inputs":[{"type":"uint256","indexed":true},{"type":"uint256","indexed":true},{"type":"uint256"},{"type":"uint256"},{"type":"uint256"},{"type":"address"},{"type":"address"},{"type":"address"},{"type":"string[]"},{"type":"string[]"}]},
 {"type":"event","name":"PieceAdded","inputs":[{"type":"uint256","indexed":true},{"type":"uint256","indexed":true},{"type":"tuple","components":[{"name":"data","type":"bytes"}]},{"type":"string[]"},{"type":"string[]"}]}
]`)

var (
	createArgs = arguments("address", "uint256", "string[]", "string[]", "bytes")
	addArgs    = arguments("uint256", "string[][]", "string[][]", "bytes")
)

type pieceCID struct{ Data []byte }
type packedCID struct{ Header, Root [32]byte }

func mustABI(source string) abi.ABI {
	a, err := abi.JSON(strings.NewReader(source))
	if err != nil {
		panic(err)
	}
	return a
}

func arguments(kinds ...string) abi.Arguments {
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

type block struct {
	Hash         common.Hash   `json:"hash"`
	Number       *hexutil.Uint64 `json:"number"`
	Transactions []common.Hash `json:"transactions"`
}

func (c *Client) block(ctx context.Context, selector any) (*block, error) {
	var out *block
	if err := c.chain.CallContext(ctx, &out, "eth_getBlockByNumber", selector, false); err != nil {
		return nil, fmt.Errorf("read backend chain block: %w", err)
	}
	if out != nil && (out.Hash == (common.Hash{}) || out.Number == nil) {
		return nil, errors.New("backend chain returned an invalid block identity")
	}
	return out, nil
}

func (c *Client) head(ctx context.Context) (*block, error) {
	view, err := c.block(ctx, "latest")
	if err == nil && view == nil {
		err = errors.New("backend chain has no canonical head")
	}
	return view, err
}

func (c *Client) Head(ctx context.Context) (uint64, error) {
	view, err := c.head(ctx)
	if err != nil {
		return 0, err
	}
	return uint64(*view.Number), nil
}

func (c *Client) canonicalBlock(ctx context.Context, number uint64, hash common.Hash) (*block, error) {
	out, err := c.block(ctx, hexutil.Uint64(number))
	if err != nil || out == nil || out.Hash != hash {
		return nil, err
	}
	if uint64(*out.Number) != number {
		return nil, errors.New("backend chain returned a block at the wrong height")
	}
	return out, nil
}

func (c *Client) Canonical(ctx context.Context, inclusion *Inclusion) (bool, error) {
	if inclusion == nil || inclusion.BlockHash == (common.Hash{}) {
		return false, nil
	}
	out, err := c.canonicalBlock(ctx, inclusion.BlockNumber, inclusion.BlockHash)
	return out != nil, err
}

func (c *Client) isFinal(head, blockNumber uint64) bool {
	return head >= blockNumber && head-blockNumber >= c.cfg.Depth
}

func (c *Client) checkCreation(ctx context.Context, view *block, number uint64, hash common.Hash) error {
	if hash == (common.Hash{}) || !c.isFinal(uint64(*view.Number), number) {
		return ErrDatasetNotReady
	}
	out, err := c.canonicalBlock(ctx, number, hash)
	if err == nil && out == nil {
		return ErrDatasetNotReady
	}
	return err
}

func (c *Client) readContract(ctx context.Context, view *block, to common.Address, method abi.Method, inputs ...any) ([]any, error) {
	args, err := method.Inputs.Pack(inputs...)
	if err != nil {
		return nil, err
	}
	call := struct {
		To common.Address `json:"to"`
		Data hexutil.Bytes `json:"data"`
	}{to, append(append(make([]byte, 0, len(method.ID)+len(args)), method.ID...), args...)}
	var raw hexutil.Bytes
	if err := c.chain.CallContext(ctx, &raw, "eth_call", call, rpc.BlockNumberOrHashWithHash(view.Hash, true)); err != nil {
		return nil, fmt.Errorf("read backend %s: %w", method.Name, err)
	}
	if len(raw) != 32*len(method.Outputs) {
		return nil, fmt.Errorf("invalid backend %s result length", method.Name)
	}
	result, err := method.Outputs.Unpack(raw)
	if err != nil {
		return nil, fmt.Errorf("decode backend %s: %w", method.Name, err)
	}
	return result, nil
}

func (c *Client) readUint(ctx context.Context, view *block, to common.Address, method abi.Method, inputs ...any) (*big.Int, error) {
	result, err := c.readContract(ctx, view, to, method, inputs...)
	if err != nil {
		return nil, err
	}
	return result[0].(*big.Int), nil
}

func (c *Client) nonce(ctx context.Context, view *block, nonce uint64) (*big.Int, error) {
	return c.readUint(ctx, view, c.cfg.FWSS, fwssABI.Methods["clientNonces"], c.cfg.Payer, uintBig(nonce))
}

func (c *Client) unusedNonce(ctx context.Context, nonce uint64) (*block, error) {
	view, err := c.head(ctx)
	if err != nil {
		return nil, err
	}
	value, err := c.nonce(ctx, view, nonce)
	if err != nil {
		return nil, err
	}
	if value.Sign() != 0 {
		return nil, ErrNonceConsumed
	}
	return view, nil
}

func (c *Client) checkDataset(ctx context.Context, view *block, datasetID, clientID uint64) error {
	id := uintBig(datasetID)
	listener, err := c.readContract(ctx, view, c.cfg.Verifier, verifierABI.Methods["getDataSetListener"], id)
	if err != nil {
		return err
	}
	if listener[0].(common.Address) != c.cfg.FWSS {
		return errors.New("backend dataset has an unexpected verifier listener")
	}
	info, err := c.readContract(ctx, view, c.cfg.FWSS, fwssABI.Methods["getDataSet"], id)
	if err != nil {
		return err
	}
	if info[0].(*big.Int).Sign() == 0 || info[3].(common.Address) != c.cfg.Payer || info[4].(common.Address) != c.cfg.Payee || info[5].(common.Address) != c.cfg.Payee || info[7].(*big.Int).Cmp(uintBig(clientID)) != 0 || info[12].(*big.Int).Cmp(id) != 0 {
		return errors.New("backend dataset has an unexpected FWSS binding")
	}
	return nil
}
