package proving

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/clientservice"
	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
)

// Bound each copy without letting the number of untried routes shorten a read.
const witnessAttemptTimeout = 2500 * time.Millisecond

func (w *Worker) source(incarnation clientservice.DatasetIncarnation) Source {
	return func(ctx context.Context, pieceID uint64, piece piececid.Piece, leaves []uint64) ([]devnetwitness.Proof, error) {
		member, err := w.admission.MembershipForDataset(ctx, w.chainCfg.ChainID, incarnation, pieceID)
		if err != nil {
			return nil, err
		}
		return resolveWitnesses(ctx, member, w.fwss, piece, leaves, w.witnessSources)
	}
}

func resolveWitnesses(ctx context.Context, member clientservice.Membership, fwss string, piece piececid.Piece, leaves []uint64,
	sources func(context.Context, string) ([]string, error)) ([]devnetwitness.Proof, error) {
	// Membership authorizes sourcing only the verifier's challenged piece on
	// this route; Storage then selects among usable copies of that content.
	cid := piece.String()
	if member.PieceCID != cid || member.FWSS != fwss {
		return nil, errors.New("challenge does not match retained client-facing membership")
	}
	uris, err := sources(ctx, cid)
	if err != nil {
		return nil, err
	}
	if len(uris) == 0 {
		return nil, errors.New("no usable storage witness source")
	}
	for _, uri := range uris {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		attempt, cancel := context.WithTimeout(ctx, witnessAttemptTimeout)
		proofs, fetchErr := devnetwitness.Fetch(attempt, uri, piece, leaves)
		cancel()
		if fetchErr == nil {
			return proofs, nil
		}
		err = fetchErr
	}
	return nil, err
}
