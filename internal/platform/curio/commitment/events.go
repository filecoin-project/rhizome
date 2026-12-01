package commitment

import (
	"bytes"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/filecoin-project/rhizome/internal/platform/evm/chainevidence"
	"github.com/filecoin-project/rhizome/internal/protocol/contractevents"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

func (c *Client) checkEvents(op Operation, receipt *minedReceipt, out *Inclusion, expected outcome) error {
	set := uintBig(expected.dataset)
	payee := common.BytesToHash(c.cfg.Payee[:])
	var verifierCreated, fwssCreated bool
	var verifierCount, fwssCount int
	pieces := make([]piececid.Piece, len(op.PieceCIDs))
	for i, text := range op.PieceCIDs {
		piece, err := piececid.ParseText(text)
		if err != nil {
			return fmt.Errorf("invalid saved piece %d: %w", i, err)
		}
		pieces[i] = piece
	}
	sequence := chainevidence.LogSequence{TxHash: out.TxHash, BlockHash: out.BlockHash, BlockNumber: out.BlockNumber, TxIndex: uint64(*receipt.Index)}
	for _, log := range receipt.Logs {
		if !sequence.Accept(log) {
			return errors.New("invalid receipt log position")
		}
		if len(log.Topics) == 0 {
			continue
		}
		topic := log.Topics[0]
		switch {
		case log.Address == c.cfg.Verifier && topic == contractevents.PDPDataSetCreated.ID:
			event, err := contractevents.PDPDataSetCreated.Decode(log)
			if err != nil || op.Kind != Create || verifierCreated || event.SetId.Cmp(set) != 0 || log.Topics[2] != payee {
				return errors.New("unexpected verifier dataset creation event")
			}
			verifierCreated = true
		case log.Address == c.cfg.FWSS && topic == contractevents.FWSSDataSetCreated.ID:
			event, err := contractevents.FWSSDataSetCreated.Decode(log)
			if err != nil || op.Kind != Create || fwssCreated || event.DataSetId.Cmp(set) != 0 || event.ProviderId.Sign() == 0 {
				return errors.New("unexpected FWSS dataset creation event")
			}
			if event.PdpRailId.Sign() == 0 || event.Payer != c.cfg.Payer || event.ServiceProvider != c.cfg.Payee || event.Payee != c.cfg.Payee ||
				len(event.MetadataKeys) != 0 || len(event.MetadataValues) != 0 {
				return errors.New("FWSS creation event contradicts the backend payer, payee, or metadata")
			}
			fwssCreated = true
		case log.Address == c.cfg.Verifier && topic == contractevents.PDPPiecesAddedV2.ID:
			if op.Kind != Add || verifierCount == len(pieces) {
				return errors.New("unexpected verifier append event")
			}
			rest, first := pieces[verifierCount:], expected.first+uint64(verifierCount)
			count, err := matchPacked(log, set, first, rest)
			if err != nil {
				return err
			}
			verifierCount += count
		case log.Address == c.cfg.FWSS && topic == contractevents.FWSSPieceAdded.ID:
			if op.Kind != Add || fwssCount == len(pieces) {
				return errors.New("unexpected FWSS append event")
			}
			event, err := contractevents.FWSSPieceAdded.Decode(log)
			if err != nil {
				return fmt.Errorf("decode FWSS append event: %w", err)
			}
			if event.DataSetId.Cmp(set) != 0 || !event.PieceId.IsUint64() || event.PieceId.Uint64() != expected.first+uint64(fwssCount) {
				return errors.New("unexpected FWSS append dataset or piece ID")
			}
			if !bytes.Equal(event.PieceCid.Data, pieces[fwssCount].Bytes) || len(event.Keys) != 0 || len(event.Values) != 0 {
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

func matchPacked(log *types.Log, set *big.Int, first uint64, pieces []piececid.Piece) (int, error) {
	event, err := contractevents.PDPPiecesAddedV2.Decode(log)
	if err != nil {
		return 0, fmt.Errorf("decode verifier packed append event: %w", err)
	}
	start, cids := event.FirstPieceId, event.PieceCids
	if event.SetId.Cmp(set) != 0 || !start.IsUint64() || start.Uint64() != first || len(cids) == 0 || len(cids) > len(pieces) {
		return 0, errors.New("unexpected verifier packed append position or count")
	}
	for i, cid := range cids {
		piece := pieces[i]
		if common.Hash(cid.Header) != common.BytesToHash(piece.Header()) || cid.Root != piece.Root() {
			return 0, errors.New("verifier packed append event contradicts ordered backend pieces")
		}
	}
	return len(cids), nil
}
