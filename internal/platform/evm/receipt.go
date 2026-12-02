package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/uint256"
)

type Inclusion struct {
	BlockHash   common.Hash
	BlockNumber uint64
	Success     bool
	DataSetID   *uint64
	PieceIDs    []uint64
	Raw         []byte
}

func (a *Adapter) latestView(ctx context.Context) (View, error) {
	block, err := chainevidence.ReadBlock(ctx, a.client.Client(), "latest")
	if err != nil {
		return View{}, fmt.Errorf("read chain head: %w", err)
	}
	if block == nil {
		return View{}, errors.New("no latest canonical block")
	}
	return View{BlockNumber: uint64(*block.Number), BlockHash: block.Hash}, nil
}

func (a *Adapter) canonicalBlock(ctx context.Context, number uint64, hash common.Hash) (*chainevidence.Block, error) {
	block, err := chainevidence.CanonicalBlock(ctx, a.client.Client(), number, hash)
	if err != nil {
		return nil, fmt.Errorf("read chain block %d: %w", number, err)
	}
	return block, nil
}

// Canonical checks the authoritative hash reported at the retained height.
// A missing height (for example after a shorter fork) is not canonical.
func (a *Adapter) Canonical(ctx context.Context, blockNumber uint64, blockHash common.Hash) (bool, error) {
	block, err := a.canonicalBlock(ctx, blockNumber, blockHash)
	return block != nil, err
}

// RecheckReceiptBlock checks the exact block containing a previously verified
// receipt. Finality is optional; only a positive competing block proves an
// orphan. A missing height could be a lagging backend rather than a fork.
func (a *Adapter) RecheckReceiptBlock(ctx context.Context, number uint64, hash common.Hash) (canonical, finalized bool, err error) {
	client := a.client.Client()
	var final *chainevidence.Block
	var finalNumber uint64
	var anchorErr error
	if a.cfg.TrustFinalizedTag {
		finalityCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		final, _ = chainevidence.ReadBlock(finalityCtx, client, "finalized")
		if final != nil {
			finalNumber = uint64(*final.Number)
		}
		if finalNumber > number {
			anchor, err := chainevidence.CanonicalBlock(finalityCtx, client, finalNumber, final.Hash)
			switch {
			case err != nil:
				anchorErr = fmt.Errorf("verify finalized anchor: %w", err)
			case anchor == nil:
				return false, false, errors.New("finalized tag disagrees with canonical block index")
			}
		}
	}

	// Look up the receipt height after establishing the finalized boundary,
	// not on a potentially different branch before it was observed.
	block, err := chainevidence.ReadBlock(ctx, client, hexutil.Uint64(number))
	if err != nil {
		return false, false, fmt.Errorf("read receipt block %d: %w", number, err)
	}
	if block == nil || uint64(*block.Number) != number {
		return false, false, fmt.Errorf("canonical receipt block %d unavailable", number)
	}
	if final != nil {
		if finalNumber == number && final.Hash != block.Hash {
			return false, false, errors.New("finalized tag disagrees with canonical receipt block")
		}
		if finalNumber > number && finalNumber-number == 1 && final.ParentHash != (common.Hash{}) && final.ParentHash != block.Hash {
			return false, false, errors.New("finalized parent disagrees with canonical receipt block")
		}
	}
	if block.Hash != hash {
		return false, false, anchorErr
	}
	return true, anchorErr == nil && final != nil && finalNumber >= number, nil
}

// Receipt verifies this exact signed attempt and its canonical, ordered
// effects. A missing or orphaned receipt is unresolved, not a failure.
func (a *Adapter) Receipt(ctx context.Context, hash common.Hash, calldata []byte, value uint256.Int) (*Inclusion, error) {
	var raw json.RawMessage
	if err := a.client.Client().CallContext(ctx, &raw, "eth_getTransactionReceipt", hash); err != nil {
		return nil, fmt.Errorf("read transaction receipt: %w", err)
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var wire struct {
		Status *hexutil.Uint64
		Index  *hexutil.Uint64 `json:"transactionIndex"`
		From   *common.Address
		To     *common.Address
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode transaction receipt identity: %w", err)
	}
	var receipt types.Receipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, fmt.Errorf("decode transaction receipt: %w", err)
	}
	if wire.Status == nil || uint64(*wire.Status) > types.ReceiptStatusSuccessful || wire.Index == nil || wire.From == nil || *wire.From != a.cfg.Sender || wire.To == nil || *wire.To != a.cfg.Verifier || receipt.TxHash != hash || receipt.BlockHash == (common.Hash{}) || receipt.BlockNumber == nil || !receipt.BlockNumber.IsUint64() {
		return nil, errors.New("invalid transaction receipt identity")
	}
	blockNumber, index := receipt.BlockNumber.Uint64(), uint64(*wire.Index)

	tx, pending, err := a.client.TransactionByHash(ctx, hash)
	if errors.Is(err, ethereum.NotFound) || err == nil && pending {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read mined transaction: %w", err)
	}
	if tx == nil || tx.Hash() != hash {
		return nil, errors.New("receipt transaction hash does not match the signed attempt")
	}
	if err := a.checkTransaction(tx, calldata, value.Big()); err != nil {
		return nil, fmt.Errorf("receipt transaction differs from accepted call: %w", err)
	}

	out := &Inclusion{BlockHash: receipt.BlockHash, BlockNumber: blockNumber, Success: receipt.Status == types.ReceiptStatusSuccessful, Raw: raw}
	if bytes.HasPrefix(calldata, contractevents.PDPABI.Methods["getDataSetLeafCount"].ID) {
		if len(receipt.Logs) != 0 {
			return nil, errors.New("inert verifier cancellation emitted logs")
		}
	} else if out.Success {
		if err := a.correlateSuccess(out, &receipt, calldata); err != nil {
			return nil, fmt.Errorf("uncorrelated successful receipt: %w", err)
		}
	} else if len(receipt.Logs) != 0 {
		return nil, errors.New("reverted receipt contains logs")
	}
	block, err := a.canonicalBlock(ctx, blockNumber, receipt.BlockHash)
	if err != nil || block == nil {
		return nil, err
	}
	if !block.HasTransaction(index, hash) {
		return nil, errors.New("receipt transaction is not at its reported index in the canonical block")
	}
	return out, nil
}

func (a *Adapter) correlateSuccess(out *Inclusion, receipt *types.Receipt, calldata []byte) error {
	method := contractevents.PDPABI.Methods["addPieces"]
	if !bytes.HasPrefix(calldata, method.ID) {
		return errors.New("unexpected saved verifier method")
	}
	fields, err := chainevidence.UnpackCanonical(method.Inputs, calldata[len(method.ID):])
	if err != nil {
		return fmt.Errorf("decode saved verifier call: %w", err)
	}
	rawSetID, listener := fields[0].(*big.Int), fields[1].(common.Address)
	if !rawSetID.IsUint64() {
		return errors.New("saved call dataset ID exceeds uint64")
	}
	setID := rawSetID.Uint64()
	cids := *abi.ConvertType(fields[2], new([]contractevents.CidsCid)).(*[]contractevents.CidsCid)
	combined := setID == 0
	if len(cids) == 0 || combined && listener != a.cfg.FWSS || !combined && listener != (common.Address{}) {
		return errors.New("unexpected saved call route or piece count")
	}
	create, add, err := decodePayloads(combined, fields[3].([]byte))
	if err != nil {
		return fmt.Errorf("decode saved authorization: %w", err)
	}
	if len(add.keys) != 0 && len(add.keys) != len(cids) {
		return errors.New("invalid saved authorization metadata")
	}

	var pdpSet, fwssSet uint64
	pdpPieces, fwssPieces := make([]uint64, 0, len(cids)), make([]uint64, 0, len(cids))
	sequence := chainevidence.LogSequence{TxHash: receipt.TxHash, BlockHash: receipt.BlockHash, BlockNumber: out.BlockNumber, TxIndex: uint64(receipt.TransactionIndex)}
	for _, log := range receipt.Logs {
		if !sequence.Accept(log) {
			return errors.New("invalid receipt log position")
		}
		if len(log.Topics) == 0 {
			continue
		}
		var topic = log.Topics[0]
		switch {
		case log.Address == a.cfg.Verifier && topic == contractevents.PDPDataSetCreated.ID:
			event, err := contractevents.PDPDataSetCreated.Decode(log)
			if err != nil || !combined || pdpSet != 0 || log.Topics[2] != common.BytesToHash(a.cfg.Sender[:]) {
				return errors.New("unexpected verifier dataset creation event")
			}
			if !event.SetId.IsUint64() || event.SetId.Sign() == 0 {
				return errors.New("verifier created an invalid dataset ID")
			}
			pdpSet = event.SetId.Uint64()
		case log.Address == a.cfg.FWSS && topic == contractevents.FWSSDataSetCreated.ID:
			event, err := contractevents.FWSSDataSetCreated.Decode(log)
			if err != nil || !combined || fwssSet != 0 {
				return errors.New("unexpected FWSS dataset creation event")
			}
			if !event.DataSetId.IsUint64() || event.DataSetId.Sign() == 0 || event.Payer != create.payer || event.ServiceProvider != a.cfg.Sender || event.Payee != a.cfg.Payee ||
				!slices.Equal(event.MetadataKeys, create.keys) || !slices.Equal(event.MetadataValues, create.values) {
				return errors.New("FWSS dataset creation contradicts the saved authorization")
			}
			fwssSet = event.DataSetId.Uint64()
		case log.Address == a.cfg.Verifier && topic == contractevents.PDPPiecesAddedV2.ID:
			expectedSet := setID
			if combined {
				expectedSet = pdpSet
			}
			if expectedSet == 0 || len(pdpPieces) == len(cids) {
				return errors.New("unexpected verifier piece event")
			}
			pdpPieces, err = matchPackedPieces(log, expectedSet, cids, pdpPieces)
			if err != nil {
				return err
			}
		case log.Address == a.cfg.FWSS && topic == contractevents.FWSSPieceAdded.ID:
			expectedSet := setID
			if combined {
				expectedSet = fwssSet
			}
			i := len(fwssPieces)
			if expectedSet == 0 || i >= len(cids) {
				return errors.New("unexpected FWSS piece event")
			}
			event, err := contractevents.FWSSPieceAdded.Decode(log)
			if err != nil {
				return fmt.Errorf("decode FWSS piece event: %w", err)
			}
			if !matchesUint64(event.DataSetId, expectedSet) {
				return errors.New("unexpected FWSS piece dataset")
			}
			if !event.PieceId.IsUint64() {
				return errors.New("FWSS piece ID exceeds uint64")
			}
			var keys, metadata []string
			if len(add.keys) != 0 {
				keys, metadata = add.keys[i], add.values[i]
			}
			if !bytes.Equal(event.PieceCid.Data, cids[i].Data) || !slices.Equal(event.Keys, keys) || !slices.Equal(event.Values, metadata) {
				return errors.New("FWSS piece event contradicts the saved ordered content")
			}
			fwssPieces = append(fwssPieces, event.PieceId.Uint64())
		}
	}
	if combined {
		if pdpSet == 0 || pdpSet != fwssSet {
			return errors.New("missing or contradictory dataset creation events")
		}
		setID = pdpSet
	}
	if len(pdpPieces) != len(cids) || len(fwssPieces) != len(cids) {
		return errors.New("missing ordered piece events")
	}
	if combined && pdpPieces[0] != 0 {
		return errors.New("new dataset must start at piece zero")
	}
	for i, id := range pdpPieces {
		if id != fwssPieces[i] || i > 0 && (id == 0 || id-1 != pdpPieces[i-1]) {
			return errors.New("contradictory or noncontiguous piece IDs")
		}
	}
	out.DataSetID, out.PieceIDs = &setID, pdpPieces
	return nil
}

func matchPackedPieces(log *types.Log, setID uint64, expected []contractevents.CidsCid, ids []uint64) ([]uint64, error) {
	event, err := contractevents.PDPPiecesAddedV2.Decode(log)
	if err != nil {
		return nil, fmt.Errorf("decode verifier packed piece event: %w", err)
	}
	if !matchesUint64(event.SetId, setID) {
		return nil, errors.New("unexpected verifier packed piece dataset")
	}
	cids := event.PieceCids
	if len(cids) == 0 || len(cids) > len(expected)-len(ids) {
		return nil, errors.New("unexpected verifier packed piece count")
	}
	if !event.FirstPieceId.IsUint64() || uint64(len(cids)-1) > math.MaxUint64-event.FirstPieceId.Uint64() {
		return nil, errors.New("verifier packed piece IDs exceed uint64")
	}
	first := event.FirstPieceId.Uint64()
	for i, cid := range cids {
		piece := expected[len(ids)].Data
		if len(piece) < 33 || len(piece) > 64 || common.Hash(cid.Header) != common.BytesToHash(piece[:len(piece)-32]) || !bytes.Equal(cid.Root[:], piece[len(piece)-32:]) {
			return nil, errors.New("verifier packed event does not match the saved ordered content")
		}
		ids = append(ids, first+uint64(i))
	}
	return ids, nil
}
