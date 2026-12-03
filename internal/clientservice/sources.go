package clientservice

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/provider"

	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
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

func (a *service) checkSources(ctx context.Context, pieces []piececid.Piece, ids []string) ([]Entry, error) {
	assert.That(ctx, len(pieces) == len(ids), "verified pieces and upload IDs have matching counts",
		"piece_count", len(pieces), "upload_id_count", len(ids))
	if a.cfg.LookupUpload == nil || a.cfg.MinimumRetention <= 0 {
		return nil, errSourceUnconfirmed
	}
	entries := make([]Entry, len(pieces))
	uploads := make(map[string]Upload, len(pieces))
	targets := make(map[ProviderID]UploadProvider)
	// Resolve every retained binding before contacting any source in the batch.
	for i, piece := range pieces {
		size := uint64(piece.RawSize())
		if size < 127 || size > devnetwitness.MaxRawSize {
			return nil, errPieceSize
		}
		if len(ids[i]) != 36 {
			return nil, errUploadID
		}
		upload, ok := uploads[ids[i]]
		if !ok {
			var err error
			upload, err = a.db.GetDeploymentUpload(ctx, a.deployment, a.client, ids[i])
			if errors.Is(err, ErrNotFound) {
				return nil, errUnknownUpload
			}
			if err != nil {
				return nil, errUnavailable
			}
			uploads[ids[i]] = upload
		}
		target, ok := targets[upload.ProviderID]
		if !ok {
			target, ok = a.cfg.LookupUpload(provider.ID(upload.ProviderID))
			if !ok || target.ID != upload.ProviderID || target.Refresh == nil {
				return nil, errSourceUnconfirmed
			}
			targets[upload.ProviderID] = target
		}
		bound := upload.Constraints
		cid := piece.String()
		if size > bound.MaxSize || (bound.PieceCID != "" && bound.PieceCID != cid) || (bound.Size != nil && *bound.Size != size) {
			return nil, errUploadConstraints
		}
		entries[i] = Entry{UploadID: upload.ID, PieceCID: cid, ProviderID: target.ID}
	}

	type sourceKey struct {
		provider ProviderID
		cid      string
	}
	type observation struct {
		url       string
		at, until time.Time
	}
	checked := make(map[sourceKey]observation, len(pieces))
	for i := range entries {
		entry := &entries[i]
		key := sourceKey{entry.ProviderID, entry.PieceCID}
		evidence, ok := checked[key]
		if !ok {
			target := targets[entry.ProviderID]
			source, err := a.pieceSource(target.RetrievalURL)
			if err != nil {
				return nil, errSourceUnconfirmed
			}
			observedAt := time.Now().UTC()
			retrievalURL, err := source.Head(ctx, entry.PieceCID, uint64(pieces[i].RawSize()))
			if errors.Is(err, pdphttp.ErrPieceSizeMismatch) {
				return nil, errSourceLength
			}
			if err != nil {
				return nil, errSourceUnconfirmed
			}
			request := staging.RefreshRequest{
				PieceCID: entry.PieceCID, RetainUntil: time.Now().UTC().Add(a.cfg.MinimumRetention + commitWait + retentionClockMargin),
			}
			result, err := target.Refresh(ctx, request)
			if err != nil || result.PieceCID != entry.PieceCID || !result.WitnessReady ||
				result.RetainedUntil.Before(a.minimumSourceDeadline()) {
				return nil, errSourceUnconfirmed
			}
			evidence = observation{retrievalURL, observedAt, result.RetainedUntil.UTC()}
			checked[key] = evidence
		}
		entry.RetrievalURL, entry.ObservedAt, entry.RetainedUntil = evidence.url, evidence.at, evidence.until
	}
	return entries, nil
}

func (a *service) minimumSourceDeadline() time.Time {
	return time.Now().Add(a.cfg.MinimumRetention + retentionClockMargin)
}
