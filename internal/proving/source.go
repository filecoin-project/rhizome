package proving

import (
	"context"
	"errors"

	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

func (w *Worker) source(dataset uint64) Source {
	return func(ctx context.Context, pieceID uint64, piece piececid.Piece, leaves []uint64) ([]devnetwitness.Proof, error) {
		member, err := w.admission.Membership(ctx, w.chainCfg.ChainID.String(), dataset, pieceID)
		if err != nil {
			return nil, err
		}
		if member.PieceCID != piece.String() {
			return nil, errors.New("challenge does not match retained client-facing membership")
		}
		return devnetwitness.Fetch(ctx, member.Route.PieceURL(member.PieceCID), piece, leaves)
	}
}
