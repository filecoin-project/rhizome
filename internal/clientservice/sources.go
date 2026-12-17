package clientservice

import (
	"context"
	"errors"
	"time"

	"github.com/filecoin-project/rhizome/internal/platform/assert"
	"github.com/filecoin-project/rhizome/internal/platform/curio/staging"
	"github.com/filecoin-project/rhizome/internal/platform/devnetwitness"
	"github.com/filecoin-project/rhizome/internal/protocol/pdphttp"
	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/provider"
	"github.com/filecoin-project/rhizome/internal/storage"
)

var (
	errPieceSize         = errors.New("piece size outside supported bounds")
	errUploadID          = errors.New("invalid upload ID")
	errUnknownUpload     = errors.New("unknown upload ID")
	errUploadConstraints = errors.New("piece does not match upload constraints")
	errSourceLength      = errors.New("provider length does not match the signed piece")
	errSourceUnconfirmed = errors.New("provider has not confirmed the staged piece")
)

// Leave room for clock disagreement between the provider and Rhizome.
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

// Cover the entire commit budget, including waits for planning and source locks.
// Use the same horizon for every refresh and the final locked check.
func (a *service) minimumSourceDeadline() time.Time {
	return time.Now().UTC().Add(a.cfg.MinimumRetention + commitWait + retentionClockMargin)
}

func (a *service) checkSources(ctx context.Context, pieces []piececid.Piece, ids []string, minimumUntil time.Time) ([]Entry, SourceEvidence, error) {
	assert.That(ctx, len(pieces) == len(ids), "verified pieces and upload IDs have matching counts",
		"piece_count", len(pieces), "upload_id_count", len(ids))
	if a.cfg.LookupUpload == nil || a.cfg.MinimumRetention <= 0 {
		return nil, SourceEvidence{}, errSourceUnconfirmed
	}
	entries := make([]Entry, len(pieces))
	uploads := make(map[string]Upload, len(pieces))
	targets := make(map[ProviderID]UploadProvider)
	// Resolve every retained binding before contacting any source in the batch.
	for i, piece := range pieces {
		size := uint64(piece.RawSize())
		if size < 127 || size > devnetwitness.MaxRawSize {
			return nil, SourceEvidence{}, errPieceSize
		}
		if len(ids[i]) != 36 {
			return nil, SourceEvidence{}, errUploadID
		}
		upload, ok := uploads[ids[i]]
		if !ok {
			var err error
			upload, err = a.db.GetDeploymentUpload(ctx, a.deployment, a.client, ids[i])
			if errors.Is(err, ErrNotFound) {
				return nil, SourceEvidence{}, errUnknownUpload
			}
			if err != nil {
				return nil, SourceEvidence{}, errUnavailable
			}
			uploads[ids[i]] = upload
		}
		target, ok := targets[upload.ProviderID]
		if !ok {
			target, ok = a.cfg.LookupUpload(provider.ID(upload.ProviderID))
			if !ok || target.ID != upload.ProviderID || target.Refresh == nil {
				return nil, SourceEvidence{}, errSourceUnconfirmed
			}
			targets[upload.ProviderID] = target
		}
		bound := upload.Constraints
		if size > bound.MaxSize || (bound.PieceCID != "" && bound.PieceCID != piece.String()) || (bound.Size != nil && *bound.Size != size) {
			return nil, SourceEvidence{}, errUploadConstraints
		}
		entries[i] = Entry{UploadID: upload.ID, PieceCID: piece.Bytes}
	}

	type sourceKey struct {
		provider ProviderID
		cid      string
	}
	checked := make(map[sourceKey]int, len(pieces))
	evidence := SourceEvidence{ForEntry: make([]int, len(entries))}
	for i, piece := range pieces {
		key := sourceKey{uploads[ids[i]].ProviderID, piece.String()}
		if index, ok := checked[key]; ok {
			evidence.ForEntry[i] = index
			continue
		}
		target := targets[key.provider]
		source, err := a.pieceSource(target.RetrievalURL)
		if err != nil {
			return nil, SourceEvidence{}, errSourceUnconfirmed
		}
		observedAt := time.Now().UTC()
		retrievalURL, err := source.Head(ctx, key.cid, uint64(piece.RawSize()))
		if errors.Is(err, pdphttp.ErrPieceSizeMismatch) {
			return nil, SourceEvidence{}, errSourceLength
		}
		if err != nil {
			return nil, SourceEvidence{}, errSourceUnconfirmed
		}
		result, err := target.Refresh(ctx, staging.RefreshRequest{PieceCID: key.cid, RetainUntil: minimumUntil})
		if err != nil || result.PieceCID != key.cid || !result.WitnessReady || result.RetainedUntil.Before(minimumUntil) {
			return nil, SourceEvidence{}, errSourceUnconfirmed
		}
		checked[key] = len(evidence.Sources)
		evidence.ForEntry[i] = len(evidence.Sources)
		evidence.Sources = append(evidence.Sources, storage.StagedSource{
			PieceCID: piece.Bytes, ProviderID: string(key.provider), RetrievalURL: retrievalURL,
			AccessMode: storage.PublicSource, ObservedAt: observedAt, RetainedUntil: result.RetainedUntil.UTC(),
		})
	}
	return entries, evidence, nil
}
