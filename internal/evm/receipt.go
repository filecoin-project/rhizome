package evm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

type Inclusion struct {
	BlockHash   common.Hash
	BlockNumber uint64
	Success     bool
	DataSetID   *big.Int
	PieceIDs    []*big.Int
	Raw         []byte
}

type blockEvidence struct {
	Hash         common.Hash
	Number       *hexutil.Uint64
	Transactions []common.Hash
}

func (a *Adapter) readBlock(ctx context.Context, selector any) (*blockEvidence, error) {
	var block *blockEvidence
	if err := a.client.Client().CallContext(ctx, &block, "eth_getBlockByNumber", selector, false); err != nil {
		return nil, fmt.Errorf("read chain block %v: %w", selector, err)
	}
	if block != nil && (block.Number == nil || block.Hash == (common.Hash{})) {
		return nil, errors.New("invalid canonical block identity")
	}
	return block, nil
}

func (a *Adapter) latestView(ctx context.Context) (View, error) {
	block, err := a.readBlock(ctx, "latest")
	if err != nil {
		return View{}, err
	}
	if block == nil {
		return View{}, errors.New("no latest canonical block")
	}
	return View{BlockNumber: uint64(*block.Number), BlockHash: block.Hash}, nil
}

func (a *Adapter) canonicalBlock(ctx context.Context, number uint64, hash common.Hash) (*blockEvidence, error) {
	block, err := a.readBlock(ctx, hexutil.Uint64(number))
	if err != nil || block == nil {
		return nil, err
	}
	if uint64(*block.Number) != number {
		return nil, errors.New("canonical block has the wrong height")
	}
	if block.Hash != hash {
		return nil, nil
	}
	return block, nil
}

// Canonical checks the authoritative hash reported at the retained height.
// A missing height (for example after a shorter fork) is not canonical.
func (a *Adapter) Canonical(ctx context.Context, blockNumber uint64, blockHash common.Hash) (bool, error) {
	block, err := a.canonicalBlock(ctx, blockNumber, blockHash)
	return block != nil, err
}

// Receipt verifies this exact signed attempt and its canonical, ordered
// effects. A missing or orphaned receipt is unresolved, not a failure.
func (a *Adapter) Receipt(ctx context.Context, hash common.Hash, calldata []byte, value *big.Int) (*Inclusion, error) {
	if !validUint256(value) {
		return nil, errors.New("invalid saved verifier call value")
	}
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
	if err := a.checkTransaction(tx, calldata, value); err != nil {
		return nil, fmt.Errorf("receipt transaction differs from accepted call: %w", err)
	}

	out := &Inclusion{BlockHash: receipt.BlockHash, BlockNumber: blockNumber, Success: receipt.Status == types.ReceiptStatusSuccessful, Raw: raw}
	if out.Success {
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
	if index >= uint64(len(block.Transactions)) || block.Transactions[index] != hash {
		return nil, errors.New("receipt transaction is not at its reported index in the canonical block")
	}
	return out, nil
}

func (a *Adapter) correlateSuccess(out *Inclusion, receipt *types.Receipt, calldata []byte) error {
	method := pdpABI.Methods["addPieces"]
	if !bytes.HasPrefix(calldata, method.ID) {
		return errors.New("unexpected saved verifier method")
	}
	fields, err := unpack(method.Inputs, calldata[len(method.ID):])
	if err != nil {
		return fmt.Errorf("decode saved verifier call: %w", err)
	}
	setID, listener := fields[0].(*big.Int), fields[1].(common.Address)
	cids := *abi.ConvertType(fields[2], new([]pieceCID)).(*[]pieceCID)
	combined := setID.Sign() == 0
	if len(cids) == 0 || combined && listener != a.cfg.FWSS || !combined && (!validID(setID) || listener != (common.Address{})) {
		return errors.New("unexpected saved call route or piece count")
	}
	create, add, err := decodePayloads(combined, fields[3].([]byte))
	if err != nil {
		return fmt.Errorf("decode saved authorization: %w", err)
	}
	if len(add.keys) != 0 && len(add.keys) != len(cids) {
		return errors.New("invalid saved authorization metadata")
	}

	pdpCreate := pdpABI.Events["DataSetCreated"]
	pdpLegacy := pdpABI.Events["PiecesAdded"]
	pdpBatch := pdpABI.Events["PiecesAddedV2"]
	fwssCreate := fwssABI.Events["DataSetCreated"]
	fwssAdd := fwssABI.Events["PieceAdded"]
	var pdpSet, fwssSet *big.Int
	var pdpPieces, fwssPieces = make([]*big.Int, 0, len(cids)), make([]*big.Int, 0, len(cids))
	pdpPieceEvent := common.Hash{}
	var lastIndex uint
	for i, log := range receipt.Logs {
		if log == nil || log.Removed || log.TxHash != receipt.TxHash || log.BlockHash != receipt.BlockHash || log.BlockNumber != out.BlockNumber || log.TxIndex != receipt.TransactionIndex || i > 0 && log.Index <= lastIndex {
			return errors.New("invalid receipt log position")
		}
		lastIndex = log.Index
		if len(log.Topics) == 0 {
			continue
		}
		var topic = log.Topics[0]
		switch {
		case log.Address == a.cfg.Verifier && topic == pdpCreate.ID:
			if !combined || pdpSet != nil || len(log.Topics) != 3 || len(log.Data) != 0 || log.Topics[2] != common.BytesToHash(a.cfg.Sender[:]) {
				return errors.New("unexpected verifier dataset creation event")
			}
			pdpSet = log.Topics[1].Big()
			if !validID(pdpSet) {
				return errors.New("verifier created an invalid dataset ID")
			}
		case log.Address == a.cfg.FWSS && topic == fwssCreate.ID:
			if !combined || fwssSet != nil || len(log.Topics) != 3 {
				return errors.New("unexpected FWSS dataset creation event")
			}
			fwssSet = log.Topics[1].Big()
			values, err := unpack(fwssCreate.Inputs.NonIndexed(), log.Data)
			if err != nil || !validID(fwssSet) || values[3].(common.Address) != create.payer || values[4].(common.Address) != a.cfg.Sender || values[5].(common.Address) != a.cfg.Payee || !slices.Equal(values[6].([]string), create.keys) || !slices.Equal(values[7].([]string), create.values) {
				return errors.New("FWSS dataset creation contradicts the saved authorization")
			}
		case log.Address == a.cfg.Verifier && (topic == pdpLegacy.ID || topic == pdpBatch.ID):
			expectedSet := setID
			if combined {
				expectedSet = pdpSet
			}
			if !matchesDataSet(log, expectedSet, 2) || pdpPieceEvent != (common.Hash{}) && (topic != pdpPieceEvent || topic == pdpLegacy.ID) || len(pdpPieces) == len(cids) {
				return errors.New("unexpected verifier piece event")
			}
			pdpPieceEvent = topic
			if topic == pdpBatch.ID {
				pdpPieces, err = matchPackedPieces(pdpBatch, log.Data, cids, pdpPieces)
			} else {
				pdpPieces, err = matchLegacyPieces(pdpLegacy, log.Data, cids)
			}
			if err != nil {
				return err
			}
		case log.Address == a.cfg.FWSS && topic == fwssAdd.ID:
			expectedSet := setID
			if combined {
				expectedSet = fwssSet
			}
			i := len(fwssPieces)
			if !matchesDataSet(log, expectedSet, 3) || i >= len(cids) {
				return errors.New("unexpected FWSS piece event")
			}
			values, err := unpack(fwssAdd.Inputs.NonIndexed(), log.Data)
			if err != nil {
				return fmt.Errorf("decode FWSS piece event: %w", err)
			}
			cid := *abi.ConvertType(values[0], new(pieceCID)).(*pieceCID)
			var keys, metadata []string
			if len(add.keys) != 0 {
				keys, metadata = add.keys[i], add.values[i]
			}
			if !bytes.Equal(cid.Data, cids[i].Data) || !slices.Equal(values[1].([]string), keys) || !slices.Equal(values[2].([]string), metadata) {
				return errors.New("FWSS piece event contradicts the saved ordered content")
			}
			fwssPieces = append(fwssPieces, log.Topics[2].Big())
		}
	}
	if combined {
		if pdpSet == nil || fwssSet == nil || pdpSet.Cmp(fwssSet) != 0 {
			return errors.New("missing or contradictory dataset creation events")
		}
		setID = pdpSet
	}
	if len(pdpPieces) != len(cids) || len(fwssPieces) != len(cids) {
		return errors.New("missing ordered piece events")
	}
	if combined && pdpPieces[0].Sign() != 0 {
		return errors.New("new dataset must start at piece zero")
	}
	next := new(big.Int).Set(pdpPieces[0])
	one := big.NewInt(1)
	for i, id := range pdpPieces {
		if id.Cmp(next) != 0 || id.Cmp(fwssPieces[i]) != 0 {
			return errors.New("contradictory or noncontiguous piece IDs")
		}
		next.Add(next, one)
	}
	if next.BitLen() > 128 {
		return errors.New("piece IDs cannot be represented in the FWSS nonce outcome")
	}
	out.DataSetID, out.PieceIDs = setID, pdpPieces
	return nil
}

func matchesDataSet(log *types.Log, expected *big.Int, topics int) bool {
	if len(log.Topics) != topics || expected == nil {
		return false
	}
	return log.Topics[1] == common.Hash(uintWord(expected))
}

func matchLegacyPieces(event abi.Event, data []byte, expected []pieceCID) ([]*big.Int, error) {
	values, err := unpack(event.Inputs.NonIndexed(), data)
	if err != nil {
		return nil, fmt.Errorf("decode verifier piece event: %w", err)
	}
	ids := values[0].([]*big.Int)
	cids := *abi.ConvertType(values[1], new([]pieceCID)).(*[]pieceCID)
	if len(ids) != len(expected) || len(cids) != len(expected) {
		return nil, errors.New("unexpected verifier piece count")
	}
	for i, cid := range cids {
		if !bytes.Equal(cid.Data, expected[i].Data) {
			return nil, errors.New("verifier event does not match the saved ordered content")
		}
	}
	return ids, nil
}

func matchPackedPieces(event abi.Event, data []byte, expected []pieceCID, ids []*big.Int) ([]*big.Int, error) {
	values, err := unpack(event.Inputs.NonIndexed(), data)
	if err != nil {
		return nil, fmt.Errorf("decode verifier packed piece event: %w", err)
	}
	first := values[0].(*big.Int)
	cids := *abi.ConvertType(values[1], new([]packedCID)).(*[]packedCID)
	if len(cids) == 0 || len(cids) > len(expected)-len(ids) {
		return nil, errors.New("unexpected verifier packed piece count")
	}
	one := big.NewInt(1)
	for i, cid := range cids {
		piece := expected[len(ids)].Data
		if len(piece) < 33 || len(piece) > 64 || common.Hash(cid.Header) != common.BytesToHash(piece[:len(piece)-32]) || !bytes.Equal(cid.Root[:], piece[len(piece)-32:]) {
			return nil, errors.New("verifier packed event does not match the saved ordered content")
		}
		ids = append(ids, first)
		if i+1 < len(cids) {
			first = new(big.Int).Add(first, one)
		}
	}
	return ids, nil
}
