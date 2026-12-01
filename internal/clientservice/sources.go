package clientservice

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/pdphttp"
	"github.com/filecoin-project/rhizome/internal/piececid"
	"github.com/filecoin-project/rhizome/internal/providerio"
	"github.com/filecoin-project/rhizome/internal/store"
	"github.com/filecoin-project/rhizome/internal/witness"
)

var (
	errPieceSize         = errors.New("piece size outside supported bounds")
	errUploadID          = errors.New("invalid upload ID")
	errUnknownUpload     = errors.New("unknown upload ID")
	errUploadConstraints = errors.New("piece does not match upload constraints")
	errSourceLength      = errors.New("provider length does not match the signed piece")
	errSourceUnconfirmed = errors.New("provider has not confirmed the staged piece")
)

// Leave room for clock disagreement and demand creation immediately after the
// final admission check. The provider may guarantee less than requested.
const retentionClockMargin = 5 * time.Second

func (a *service) pieceSource(retrievalURL string) (*pdphttp.PieceSource, error) {
	if cached, ok := a.sources.Load(retrievalURL); ok {
		return cached.(*pdphttp.PieceSource), nil
	}
	source, err := pdphttp.NewPieceSource(retrievalURL, 2*time.Second)
	if err != nil {
		return nil, err
	}
	cached, _ := a.sources.LoadOrStore(retrievalURL, source)
	return cached.(*pdphttp.PieceSource), nil
}

func (a *service) checkSources(ctx context.Context, pieces []piececid.Piece, ids []string) ([]store.Entry, error) {
	if a.cfg.Refresh == nil || a.cfg.MinimumRetention <= 0 {
		return nil, errSourceUnconfirmed
	}
	type sourceKey struct {
		provider store.ProviderID
		url, cid string
	}
	type observation struct{ at, until time.Time }
	entries := make([]store.Entry, len(pieces))
	checked := make(map[sourceKey]observation, len(pieces))
	uploads := make(map[string]store.Upload, len(pieces))
	for i, piece := range pieces {
		size := uint64(piece.RawSize())
		if size < 127 || size > witness.MaxRawSize {
			return nil, errPieceSize
		}
		if len(ids[i]) != 36 {
			return nil, errUploadID
		}
		upload, ok := uploads[ids[i]]
		if !ok {
			var err error
			upload, err = a.db.GetDeploymentUpload(ctx, a.deployment, a.client, ids[i])
			if errors.Is(err, store.ErrNotFound) {
				return nil, errUnknownUpload
			}
			if err != nil {
				return nil, errUnavailable
			}
			uploads[ids[i]] = upload
		}
		bound := upload.Constraints
		cid := piece.String()
		if size > bound.MaxSize || (bound.PieceCID != "" && bound.PieceCID != cid) || (bound.Size != nil && *bound.Size != size) {
			return nil, errUploadConstraints
		}

		key := sourceKey{upload.ProviderID, upload.Route.RetrievalURL, cid}
		evidence, ok := checked[key]
		if !ok {
			source, err := a.pieceSource(key.url)
			if err != nil {
				return nil, errSourceUnconfirmed
			}
			observedAt := time.Now().UTC()
			err = source.Head(ctx, cid, size)
			if errors.Is(err, pdphttp.ErrPieceSizeMismatch) {
				return nil, errSourceLength
			}
			if err != nil {
				return nil, errSourceUnconfirmed
			}
			request := providerio.RefreshRequest{
				PieceCID: cid, RetainUntil: time.Now().UTC().Add(a.cfg.MinimumRetention + commitWait + retentionClockMargin),
			}
			result, err := a.cfg.Refresh(ctx, key.provider, upload.Route, request)
			if err != nil || result.PieceCID != cid || !result.WitnessReady ||
				result.RetainedUntil.Before(a.minimumSourceDeadline()) {
				return nil, errSourceUnconfirmed
			}
			evidence = observation{observedAt, result.RetainedUntil.UTC()}
			checked[key] = evidence
		}
		entries[i] = store.Entry{
			UploadID: upload.ID, PieceCID: cid, ObservedAt: evidence.at, RetainedUntil: evidence.until, WitnessReady: true,
		}
	}
	return entries, nil
}

func (a *service) minimumSourceDeadline() time.Time {
	return time.Now().Add(a.cfg.MinimumRetention + retentionClockMargin)
}
