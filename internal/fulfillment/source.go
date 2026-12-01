package fulfillment

import (
	"context"
	"errors"

	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/proving"
	"github.com/filecoin-project/rhizome/internal/witness"
)

func (w *Worker) source(dataset uint64) proving.Source {
	return func(ctx context.Context, pieceID uint64, piece piececid.Piece, leaves []uint64) ([]witness.Proof, error) {
		member, err := w.admission.Membership(ctx, w.chainCfg.ChainID.String(), dataset, pieceID)
		if err != nil {
			return nil, err
		}
		if member.PieceCID != piece.String() {
			return nil, errors.New("challenge does not match retained client-facing membership")
		}
		return witness.Fetch(ctx, member.Route.PieceURL(member.PieceCID), piece, leaves)
	}
}
