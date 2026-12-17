package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

func (w *Worker) advancePull(ctx context.Context, c ioClaim) error {
	pull, err := w.store.q.ReadPull(ctx, c.id)
	if err != nil {
		return err
	}
	cid, profile := pull.PieceCid, pull.RequiredProfile
	piece, err := piececid.ParseBinary(cid)
	if err != nil {
		return err
	}
	req := PullRequest{ID: c.id, SourceURL: pull.SourceUrl, PieceCID: piece.String(), ByteLimit: uint64(piece.RawSize())}
	provider := w.providers[pull.ProviderID]
	sourceProvider := w.providers[pull.SourceProvider]
	var currentRoute string
	if sourceProvider.RetrievalURL != "" {
		currentRoute = sourceProvider.RetrievalURL + "/" + req.PieceCID
	}
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, [][]byte{cid}, profile); err != nil {
			return err
		}
		q := storagesql.New(tx)
		lockedDatasets, err := q.LockPullDatasets(ctx, storagesql.LockPullDatasetsParams{ID: c.id, Payee: provider.Payee})
		if err != nil {
			return err
		}
		if err := q.LockPullStagedSource(ctx, c.id); err != nil {
			return err
		}
		// A destination enabled since the locking statement cannot authorize first issue.
		state, err := q.PullIssueState(ctx, storagesql.PullIssueStateParams{
			ID: c.id, Payee: provider.Payee, CurrentRoute: currentRoute, LockedDatasetIds: lockedDatasets,
			ReadyMarginMs: readyMargin.Milliseconds(), ProtectionTarget: protectionTarget,
		})
		if err != nil {
			return err
		}
		if state.IssuedAt.Valid {
			if provider.Operations == nil {
				return errors.New("pull's original destination provider is not configured")
			}
			issuedAt = state.IssuedAt.Time
			return fenceIO(ctx, tx, c)
		}
		if !state.CanIssue || sourceProvider.Operations == nil || !w.isEligible(pull.ProviderID) {
			if err := q.FinishPull(ctx, storagesql.FinishPullParams{ID: c.id}); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		issued, err := q.MarkPullIssued(ctx, c.id)
		if err != nil {
			return err
		}
		issuedAt = issued.Time
		return fenceIO(ctx, tx, c)
	}); err != nil || issuedAt.IsZero() {
		return err
	}
	result, err := provider.Operations.Pull(ctx, req)
	if err != nil {
		return err
	}
	if !result.DefinitiveFailure && result.StagingReference == "" {
		if result.PieceCID != "" || result.RetrievalURL != "" || !result.RetainedUntil.IsZero() {
			return errors.New("pull result omitted the exact staging reference")
		}
		return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, retryDelay) })
	}
	if !result.DefinitiveFailure && (result.PieceCID != req.PieceCID || !validURL(result.RetrievalURL) || !result.RetainedUntil.After(issuedAt)) {
		return errors.New("pull returned invalid or uncorrelated staging evidence")
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockProtection(ctx, tx, [][]byte{cid}, profile); err != nil {
			return err
		}
		q := storagesql.New(tx)
		if !result.DefinitiveFailure {
			// A recovered response is the exact result of the original request,
			// not proof that the source was re-observed at recovery time.
			if err := saveSource(ctx, q, StagedSource{
				PieceCID: cid, ProviderID: pull.ProviderID, Reference: result.StagingReference, AccessMode: PublicSource,
				RetrievalURL: result.RetrievalURL, ObservedAt: issuedAt, RetainedUntil: result.RetainedUntil,
			}); err != nil {
				return err
			}
		}
		if err := q.FinishPull(ctx, storagesql.FinishPullParams{ID: c.id, Failed: result.DefinitiveFailure}); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}

func (w *Worker) advanceRefresh(ctx context.Context, c ioClaim) error {
	refresh, err := w.store.q.ReadRefresh(ctx, c.id)
	if err != nil {
		return err
	}
	cid, source := refresh.PieceCid, refresh.SourceID
	piece, err := piececid.ParseBinary(cid)
	if err != nil {
		return err
	}
	req := RefreshRequest{
		ID: c.id, ProviderID: refresh.ProviderID, PieceCID: piece.String(),
		StagingReference: refresh.Reference, RetainUntil: refresh.RetainUntil.Time,
	}
	provider := w.providers[req.ProviderID]
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		if err := q.LockSourceProtection(ctx, cid); err != nil {
			return err
		}
		if err := q.LockRefreshSource(ctx, c.id); err != nil {
			return err
		}
		state, err := q.RefreshIssueState(ctx, storagesql.RefreshIssueStateParams{ID: c.id, ProtectionTarget: protectionTarget})
		if err != nil {
			return err
		}
		if state.IssuedAt.Valid {
			if provider.Operations == nil {
				return errors.New("refresh's original provider is not configured")
			}
			issuedAt = state.IssuedAt.Time
			return fenceIO(ctx, tx, c)
		}
		if !state.Needed || provider.Operations == nil {
			if err := q.FinishRefresh(ctx, c.id); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		issued, err := q.MarkRefreshIssued(ctx, c.id)
		if err != nil {
			return err
		}
		issuedAt = issued.Time
		return fenceIO(ctx, tx, c)
	}); err != nil || issuedAt.IsZero() {
		return err
	}
	result, err := provider.Operations.Refresh(ctx, req)
	if err != nil {
		return err
	}
	if !result.DefinitiveFailure && result.RetainedUntil.IsZero() {
		return w.store.begin(ctx, func(tx pgx.Tx) error { return finishIO(ctx, tx, c, retryDelay) })
	}
	if !result.DefinitiveFailure && result.RetainedUntil.Before(req.RetainUntil) {
		return fmt.Errorf("retention guarantee ends before the requested deadline %s", req.RetainUntil)
	}
	return w.store.begin(ctx, func(tx pgx.Tx) error {
		q := storagesql.New(tx)
		if result.DefinitiveFailure {
			// Order loss against concurrent observations by first issue,
			// not by when the response was recovered.
			if err := q.MarkSourceUnavailable(ctx, storagesql.MarkSourceUnavailableParams{ID: source, IssuedAt: timestamp(issuedAt)}); err != nil {
				return err
			}
		} else if err := q.ExtendSourceGuarantee(ctx, storagesql.ExtendSourceGuaranteeParams{
			ID: source, RetainedUntil: timestamp(result.RetainedUntil), IssuedAt: timestamp(issuedAt),
		}); err != nil {
			return err
		}
		if err := q.FinishRefresh(ctx, c.id); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}
