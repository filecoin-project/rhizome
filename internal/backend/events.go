package backend

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/rhizome/internal/evm"
)

func (c *Client) checkEvents(op Operation, receipt *minedReceipt, out *Inclusion, expected outcome) error {
	set := common.BigToHash(uintBig(expected.dataset))
	payee := common.BytesToHash(c.cfg.Payee[:])
	verifierCreate, fwssCreate := verifierABI.Events["DataSetCreated"], fwssABI.Events["DataSetCreated"]
	legacy, packed, fwssAdd := verifierABI.Events["PiecesAdded"], verifierABI.Events["PiecesAddedV2"], fwssABI.Events["PieceAdded"]
	var verifierCreated, fwssCreated bool
	var verifierCount, fwssCount int
	var verifierPieceEvent common.Hash
	pieces := make([]evm.Piece, len(op.PieceCIDs))
	for i, text := range op.PieceCIDs {
		piece, err := evm.DecodePieceCID(text)
		if err != nil {
			return fmt.Errorf("invalid saved piece %d: %w", i, err)
		}
		pieces[i] = piece
	}
	var last uint
	for i, log := range receipt.Logs {
		if log == nil || log.Removed || log.TxHash != out.TxHash || log.BlockHash != out.BlockHash || log.BlockNumber != out.BlockNumber || uint64(log.TxIndex) != uint64(*receipt.Index) || i > 0 && log.Index <= last {
			return errors.New("invalid receipt log position")
		}
		last = log.Index
		if len(log.Topics) == 0 {
			continue
		}
		topic := log.Topics[0]
		switch {
		case log.Address == c.cfg.Verifier && topic == verifierCreate.ID:
			if op.Kind != Create || verifierCreated || !matchSet(log, set, 3) || log.Topics[2] != payee || len(log.Data) != 0 {
				return errors.New("unexpected verifier dataset creation event")
			}
			verifierCreated = true
		case log.Address == c.cfg.FWSS && topic == fwssCreate.ID:
			if op.Kind != Create || fwssCreated || !matchSet(log, set, 3) || log.Topics[2] == (common.Hash{}) {
				return errors.New("unexpected FWSS dataset creation event")
			}
			args, err := fwssCreate.Inputs.NonIndexed().Unpack(log.Data)
			if err != nil || args[0].(*big.Int).Sign() == 0 || args[3].(common.Address) != c.cfg.Payer || args[4].(common.Address) != c.cfg.Payee || args[5].(common.Address) != c.cfg.Payee || len(args[6].([]string)) != 0 || len(args[7].([]string)) != 0 {
				return errors.New("FWSS creation event contradicts the backend payer, payee, or metadata")
			}
			fwssCreated = true
		case log.Address == c.cfg.Verifier && (topic == legacy.ID || topic == packed.ID):
			if op.Kind != Add || !matchSet(log, set, 2) || verifierCount == len(pieces) || verifierPieceEvent != (common.Hash{}) && (verifierPieceEvent != topic || topic == legacy.ID) {
				return errors.New("unexpected verifier append event")
			}
			verifierPieceEvent = topic
			rest, first := pieces[verifierCount:], expected.first+uint64(verifierCount)
			if topic == legacy.ID {
				if err := matchLegacy(legacy, log.Data, first, rest); err != nil {
					return err
				}
				verifierCount = len(pieces)
			} else {
				count, err := matchPacked(packed, log.Data, first, rest)
				if err != nil {
					return err
				}
				verifierCount += count
			}
		case log.Address == c.cfg.FWSS && topic == fwssAdd.ID:
			if op.Kind != Add || !matchSet(log, set, 3) || fwssCount == len(pieces) || log.Topics[2] != common.BigToHash(uintBig(expected.first+uint64(fwssCount))) {
				return errors.New("unexpected FWSS append event")
			}
			args, err := fwssAdd.Inputs.NonIndexed().Unpack(log.Data)
			if err != nil {
				return fmt.Errorf("decode FWSS append event: %w", err)
			}
			cid := *abi.ConvertType(args[0], new(pieceCID)).(*pieceCID)
			if !bytes.Equal(cid.Data, pieces[fwssCount].Bytes) || len(args[1].([]string)) != 0 || len(args[2].([]string)) != 0 {
				return errors.New("FWSS append event contradicts ordered backend pieces or metadata")
			}
			fwssCount++
		}
	}
	if op.Kind == Create && (!verifierCreated || !fwssCreated) {
		return errors.New("missing backend creation events")
	}
	if op.Kind == Add {
		if verifierCount != len(pieces) || fwssCount != len(pieces) {
			return errors.New("missing backend append events")
		}
		out.PieceIDs = make([]uint64, len(pieces))
		for i := range out.PieceIDs {
			out.PieceIDs[i] = expected.first + uint64(i)
		}
	}
	out.DataSetID = expected.dataset
	return nil
}

func matchSet(log *types.Log, set common.Hash, topics int) bool {
	return len(log.Topics) == topics && log.Topics[1] == set
}

func matchLegacy(event abi.Event, data []byte, first uint64, pieces []evm.Piece) error {
	args, err := event.Inputs.NonIndexed().Unpack(data)
	if err != nil {
		return fmt.Errorf("decode verifier append event: %w", err)
	}
	ids := args[0].([]*big.Int)
	cids := *abi.ConvertType(args[1], new([]pieceCID)).(*[]pieceCID)
	if len(ids) != len(pieces) || len(cids) != len(pieces) {
		return errors.New("unexpected verifier append count")
	}
	for i, piece := range pieces {
		if !ids[i].IsUint64() || ids[i].Uint64() != first+uint64(i) || !bytes.Equal(cids[i].Data, piece.Bytes) {
			return errors.New("verifier append event contradicts ordered backend pieces")
		}
	}
	return nil
}

func matchPacked(event abi.Event, data []byte, first uint64, pieces []evm.Piece) (int, error) {
	args, err := event.Inputs.NonIndexed().Unpack(data)
	if err != nil {
		return 0, fmt.Errorf("decode verifier packed append event: %w", err)
	}
	start := args[0].(*big.Int)
	cids := *abi.ConvertType(args[1], new([]packedCID)).(*[]packedCID)
	if !start.IsUint64() || start.Uint64() != first || len(cids) == 0 || len(cids) > len(pieces) {
		return 0, errors.New("unexpected verifier packed append position or count")
	}
	for i, cid := range cids {
		piece := pieces[i].Bytes
		if common.Hash(cid.Header) != common.BytesToHash(piece[:len(piece)-32]) || !bytes.Equal(cid.Root[:], piece[len(piece)-32:]) {
			return 0, errors.New("verifier packed append event contradicts ordered backend pieces")
		}
	}
	return len(cids), nil
}
