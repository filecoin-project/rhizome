package clientservice

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/witness"
)

var (
	errPieceSize         = errors.New("piece size outside devnet bounds")
	errUploadID          = errors.New("invalid upload ID")
	errUnknownUpload     = errors.New("unknown upload ID")
	errUploadConstraints = errors.New("piece does not match upload constraints")
	errSourceLength      = errors.New("provider length does not match the signed piece")
	errSourceUnconfirmed = errors.New("provider has not confirmed the staged piece")
)

func newPieceSource(retrievalURL string) (*pdphttp.PieceSource, error) {
	return pdphttp.NewPieceSource(retrievalURL, 2*time.Second)
}

func (a *service) checkSources(ctx context.Context, pieces []piececid.Piece, ids []string) ([]store.Entry, error) {
	entries := make([]store.Entry, len(pieces))
	type sourceKey struct{ retrievalURL, cid string }
	checked := make(map[sourceKey]struct{}, len(pieces))
	for i, piece := range pieces {
		size := piece.RawSize()
		if size < 127 || size > witness.MaxRawSize {
			return nil, errPieceSize
		}
		if len(ids[i]) != 36 {
			return nil, errUploadID
		}
		upload, err := a.db.GetUpload(ctx, a.client, ids[i])
		if errors.Is(err, store.ErrNotFound) {
			return nil, errUnknownUpload
		}
		if err != nil {
			return nil, errUnavailable
		}
		bound := upload.Constraints
		cid := piece.String()
		if (bound.PieceCID != "" && bound.PieceCID != cid) || (bound.Size != nil && *bound.Size != uint64(size)) {
			return nil, errUploadConstraints
		}
		entries[i] = store.Entry{UploadID: upload.ID, PieceCID: cid}

		checkKey := sourceKey{upload.Route.RetrievalURL, cid}
		if _, ok := checked[checkKey]; ok {
			continue
		}
		source := a.pieceSource
		if upload.Route.RetrievalURL != a.route.RetrievalURL {
			source, err = newPieceSource(upload.Route.RetrievalURL)
			if err != nil {
				return nil, err
			}
		}
		err = source.Head(ctx, cid, uint64(size))
		if errors.Is(err, pdphttp.ErrPieceSizeMismatch) {
			return nil, errSourceLength
		}
		if err != nil {
			return nil, errSourceUnconfirmed
		}
		checked[checkKey] = struct{}{}
	}
	return entries, nil
}
