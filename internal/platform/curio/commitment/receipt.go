package commitment

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
)

var errWrongReceipt = errors.New("backend receipt does not correlate with the frozen operation")

type outcome struct{ dataset, first uint64 }

func (op Operation) recoverOutcome(word *big.Int) (outcome, error) {
	if op.Kind == Create {
		if word.IsUint64() && word.Sign() > 0 {
			return outcome{dataset: word.Uint64()}, nil
		}
	} else {
		var packed [32]byte
		word.FillBytes(packed[:])
		if binary.BigEndian.Uint64(packed[16:24]) == 0 && binary.BigEndian.Uint64(packed[24:]) == op.DataSetID {
			high, low := binary.BigEndian.Uint64(packed[:8]), binary.BigEndian.Uint64(packed[8:16])
			count := uint64(len(op.PieceCIDs))
			switch {
			case high == 0 && low >= count:
				return outcome{dataset: op.DataSetID, first: low - count}, nil
			case high == 1 && low == 0:
				// The exclusive next ID can exceed uint64 by one; the assigned IDs cannot.
				return outcome{dataset: op.DataSetID, first: math.MaxUint64 - (count - 1)}, nil
			}
		}
	}
	return outcome{}, errors.New("FWSS payer nonce belongs to a different backend operation")
}

// Observe checks both sources independently. A Curio status can lead to a
// replacement transaction but cannot authorize or finalize any chain result.
// Without a status hash the FWSS payer nonce locates a candidate on-chain
// outcome, even when Curio never persisted its original tracking row.
func (c *Client) Observe(ctx context.Context, op Operation, hash common.Hash) (*Inclusion, error) {
	if !op.valid() {
		return nil, errors.New("invalid frozen backend operation")
	}
	view, err := c.head(ctx)
	if err != nil {
		return nil, err
	}
	nonce, err := c.nonce(ctx, view, op.Nonce)
	if err != nil {
		return nil, err
	}
	if nonce.Sign() == 0 && hash == (common.Hash{}) {
		return nil, nil
	}

	var provider status
	var out *Inclusion
	if nonce.Sign() != 0 {
		expected, err := op.recoverOutcome(nonce)
		if err != nil {
			return nil, err
		}
		if hash != (common.Hash{}) {
			out, err = c.receipt(ctx, view, op, hash, &expected)
			if err != nil && !errors.Is(err, errWrongReceipt) {
				return nil, err
			}
		}
		if out == nil || !out.Success {
			out, err = c.findSuccess(ctx, view, op, expected)
			if err != nil || out == nil {
				return nil, err
			}
		}
		if hash != (common.Hash{}) {
			provider, _ = c.readStatus(ctx, op, hash)
		}
		if hash != out.TxHash && !provider.tracks(out) {
			provider, _ = c.readStatus(ctx, op, out.TxHash)
		}
	} else {
		// A revert leaves the nonce unused. Check the original hash first;
		// Curio can point us at a replacement when it was not included.
		out, err = c.receipt(ctx, view, op, hash, nil)
		if err != nil {
			return nil, err
		}
		provider, err = c.readStatus(ctx, op, hash)
		if out == nil {
			if err != nil || provider.confirmedHash == (common.Hash{}) || provider.confirmedHash == hash {
				return nil, err
			}
			out, err = c.receipt(ctx, view, op, provider.confirmedHash, nil)
			if err != nil || out == nil {
				return nil, err
			}
		}
	}
	// The captured head must still be canonical: both the nonce outcome and
	// confirmation depth refer to that head, not to a later possible fork.
	canonical, err := c.canonicalBlock(ctx, uint64(*view.Number), view.Hash)
	if err != nil || canonical == nil {
		return nil, err
	}
	out.Finalized = c.isFinal(uint64(*view.Number), out.BlockNumber)
	out.ProviderTracked = provider.tracks(out)
	return out, nil
}

func (c *Client) findSuccess(ctx context.Context, view *chainevidence.Block, op Operation, expected outcome) (*Inclusion, error) {
	set := common.BigToHash(uintBig(expected.dataset))
	topics := []common.Hash{contractevents.FWSSDataSetCreated.ID, set}
	if op.Kind == Add {
		topics = []common.Hash{contractevents.FWSSPieceAdded.ID, set, common.BigToHash(uintBig(expected.first))}
	}
	// The topic keys (dataset and first piece) are unique on the canonical
	// chain. Don't use StartBlock as a lower bound: a reorg could shorten
	// the chain between preparation and submission.
	filter := struct {
		FromBlock hexutil.Uint64 `json:"fromBlock"`
		ToBlock   hexutil.Uint64 `json:"toBlock"`
		Address   common.Address `json:"address"`
		Topics    []common.Hash  `json:"topics"`
	}{ToBlock: *view.Number, Address: c.cfg.FWSS, Topics: topics}
	var logs []types.Log
	if err := c.chain.CallContext(ctx, &logs, "eth_getLogs", filter); err != nil {
		return nil, fmt.Errorf("locate consumed backend nonce: %w", err)
	}
	if len(logs) == 1 && !logs[0].Removed && logs[0].TxHash != (common.Hash{}) {
		out, err := c.receipt(ctx, view, op, logs[0].TxHash, &expected)
		if err != nil || out != nil && out.Success {
			return out, err
		}
	}
	canonical, err := c.canonicalBlock(ctx, uint64(*view.Number), view.Hash)
	if err != nil || canonical == nil {
		return nil, err
	}
	return nil, errors.New("consumed FWSS payer nonce has no matching canonical backend receipt")
}

type minedReceipt struct {
	TxHash      common.Hash     `json:"transactionHash"`
	BlockHash   common.Hash     `json:"blockHash"`
	BlockNumber *hexutil.Uint64 `json:"blockNumber"`
	Index       *hexutil.Uint64 `json:"transactionIndex"`
	From        *common.Address `json:"from"`
	To          *common.Address `json:"to"`
	Status      *hexutil.Uint64 `json:"status"`
	Logs        []*types.Log    `json:"logs"`
}

func (c *Client) receipt(ctx context.Context, view *chainevidence.Block, op Operation, hash common.Hash, expected *outcome) (*Inclusion, error) {
	var r *minedReceipt
	if err := c.chain.CallContext(ctx, &r, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("read backend receipt: %w", err)
	}
	if r == nil || r.BlockNumber != nil && *r.BlockNumber > *view.Number {
		return nil, nil
	}
	if r.TxHash != hash || r.BlockHash == (common.Hash{}) || r.BlockNumber == nil || r.Index == nil || r.From == nil || *r.From != c.cfg.Payee || r.To == nil || *r.To != c.cfg.Verifier || r.Status == nil || *r.Status > 1 {
		return nil, fmt.Errorf("%w: invalid receipt identity", errWrongReceipt)
	}
	canonical, err := c.canonicalBlock(ctx, uint64(*r.BlockNumber), r.BlockHash)
	if err != nil || canonical == nil {
		return nil, err
	}
	if !canonical.HasTransaction(uint64(*r.Index), hash) {
		return nil, fmt.Errorf("%w: transaction is not at the receipt's canonical block index", errWrongReceipt)
	}
	var tx *struct {
		Hash        common.Hash     `json:"hash"`
		BlockHash   common.Hash     `json:"blockHash"`
		BlockNumber *hexutil.Uint64 `json:"blockNumber"`
		Index       *hexutil.Uint64 `json:"transactionIndex"`
		From        *common.Address `json:"from"`
		To          *common.Address `json:"to"`
		Input       hexutil.Bytes   `json:"input"`
		Value       *hexutil.Big    `json:"value"`
	}
	if err := c.chain.CallContext(ctx, &tx, "eth_getTransactionByHash", hash); err != nil {
		return nil, fmt.Errorf("read backend mined transaction: %w", err)
	}
	if tx == nil || tx.BlockNumber == nil {
		return nil, nil
	}
	if tx.Hash != hash || tx.BlockHash != r.BlockHash || *tx.BlockNumber != *r.BlockNumber || tx.Index == nil || *tx.Index != *r.Index || tx.From == nil || *tx.From != *r.From || tx.To == nil || *tx.To != *r.To || !bytes.Equal(tx.Input, op.Calldata) || tx.Value == nil || (*big.Int)(tx.Value).Cmp(op.Value) != 0 {
		return nil, fmt.Errorf("%w: mined transaction differs from the frozen call", errWrongReceipt)
	}
	out := &Inclusion{TxHash: hash, BlockHash: r.BlockHash, BlockNumber: uint64(*r.BlockNumber), DataSetID: op.DataSetID, ClientDataSetID: op.ClientDataSetID, Success: *r.Status == 1}
	if !out.Success {
		if len(r.Logs) != 0 {
			return nil, fmt.Errorf("%w: reverted receipt contains events", errWrongReceipt)
		}
		return out, nil
	}
	if expected == nil {
		return nil, fmt.Errorf("%w: successful receipt left the FWSS payer nonce unused", errWrongReceipt)
	}
	if err := c.checkEvents(op, r, out, *expected); err != nil {
		return nil, fmt.Errorf("%w: %v", errWrongReceipt, err)
	}
	return out, nil
}
