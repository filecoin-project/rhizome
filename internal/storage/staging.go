package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/filecoin-project/rhizome/internal/protocol/piececid"
	"github.com/filecoin-project/rhizome/internal/storage/internal/storagesql"
	"github.com/jackc/pgx/v5"
)

func (w *Worker) advancePull(ctx context.Context, c ioClaim) error {
	eligible := w.eligibleIDs()
	pull, err := w.store.q.ReadPull(ctx, c.id)
	if err != nil {
		return err
	}
	var req PullRequest
	if err := json.Unmarshal(pull.Intent, &req); err != nil {
		return err
	}
	provider, err := w.provider(req.DestinationProviderID)
	if err != nil {
		return err
	}
	if provider.Scope != req.DestinationScope {
		return errors.New("pull's original destination scope is not configured")
	}
	cid, placement := pull.PieceCid, pull.PlacementID
	base := w.providers[req.SourceProviderID].RetrievalURL
	routeCurrent := base != "" && base+"/"+req.PieceCID == req.SourceURL
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		q := storagesql.New(tx)
		state, err := q.PullIssueState(ctx, storagesql.PullIssueStateParams{
			ID: c.id, EligibleProviders: eligible, SourceUrl: req.SourceURL,
			RouteCurrent: routeCurrent, SourceProvider: req.SourceProviderID,
		})
		if err != nil {
			return err
		}
		if state.IssuedAt.Valid {
			issuedAt = state.IssuedAt.Time
			return fenceIO(ctx, tx, c)
		}
		if !state.CanIssue {
			if err := finishTransfer(ctx, tx, c.id, placement, cid, "", time.Time{}, false); err != nil {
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
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		var source string
		var deadline time.Time
		if !result.DefinitiveFailure {
			// A recovered response is the exact result of the original request,
			// not proof that the source was re-observed at recovery time.
			if _, err := saveSource(ctx, tx, cid, req.DestinationProviderID, result.StagingReference, result.RetrievalURL, issuedAt, result.RetainedUntil); err != nil {
				return err
			}
			pulled, err := storagesql.New(tx).PulledSource(ctx, storagesql.PulledSourceParams{
				PieceCid: cid, ProviderID: req.DestinationProviderID, Reference: result.StagingReference,
				EligibleProviders: eligible,
			})
			if err != nil {
				return err
			}
			source = pulled.SourceID
			now, retained := pulled.CheckedAt.Time, pulled.RetainedUntil.Time
			if pulled.Available && retained.After(now) {
				deadline = commitDeadline(now, retained, int(pulled.Established))
			}
		}
		if err := finishTransfer(ctx, tx, c.id, placement, cid, source, deadline, result.DefinitiveFailure); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}

func finishTransfer(ctx context.Context, tx pgx.Tx, id, placement string, cid []byte, source string, deadline time.Time, failed bool) error {
	q := storagesql.New(tx)
	if err := q.FinishPull(ctx, storagesql.FinishPullParams{ID: id, Failed: failed, SourceID: source}); err != nil {
		return err
	}
	if !deadline.IsZero() {
		rows, err := q.SetPlacementReady(ctx, storagesql.SetPlacementReadyParams{
			ID: placement, SourceID: source, CommitBy: timestamp(deadline),
		})
		if err != nil {
			return err
		}
		if rows != 0 {
			return duePiece(ctx, tx, cid)
		}
	}
	state := "canceled"
	if failed {
		state = "failed"
	}
	if err := q.CloseWaitingPlacement(ctx, storagesql.CloseWaitingPlacementParams{ID: placement, State: state}); err != nil {
		return err
	}
	return duePiece(ctx, tx, cid)
}

func (w *Worker) advanceRefresh(ctx context.Context, c ioClaim) error {
	eligible := w.eligibleIDs()
	refresh, err := w.store.q.ReadRefresh(ctx, c.id)
	if err != nil {
		return err
	}
	cid, source := refresh.PieceCid, refresh.SourceID
	req := RefreshRequest{
		ID: c.id, ProviderID: refresh.ProviderID, StagingReference: refresh.Reference,
		RetainUntil: refresh.RetainUntil.Time,
	}
	piece, err := piececid.ParseBinary(cid)
	if err != nil {
		return err
	}
	req.PieceCID = piece.String()
	provider, err := w.provider(req.ProviderID)
	if err != nil {
		return err
	}
	var issuedAt time.Time
	if err := w.store.begin(ctx, func(tx pgx.Tx) error {
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		q := storagesql.New(tx)
		state, err := q.RefreshIssueState(ctx, storagesql.RefreshIssueStateParams{
			ID: c.id, EligibleProviders: eligible, ProtectionTarget: protectionTarget,
		})
		if err != nil {
			return err
		}
		if state.IssuedAt.Valid {
			if !state.ProviderScope.Valid || state.ProviderScope.String != provider.Scope {
				return errors.New("refresh's original provider scope is not configured")
			}
			issuedAt = state.IssuedAt.Time
			return fenceIO(ctx, tx, c)
		}
		if !state.Needed {
			if err := q.FinishRefresh(ctx, storagesql.FinishRefreshParams{ID: c.id}); err != nil {
				return err
			}
			return finishIO(ctx, tx, c, -1)
		}
		issued, err := q.MarkRefreshIssued(ctx, storagesql.MarkRefreshIssuedParams{ID: c.id, ProviderScope: provider.Scope})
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
		if err := lockPieces(ctx, tx, [][]byte{cid}); err != nil {
			return err
		}
		q := storagesql.New(tx)
		if result.DefinitiveFailure {
			// Order loss against concurrent observations by when the refresh
			// was first issued, not by when its response was recovered.
			if err := q.MarkSourceUnavailable(ctx, storagesql.MarkSourceUnavailableParams{ID: source, IssuedAt: timestamp(issuedAt)}); err != nil {
				return err
			}
		} else if err := q.ExtendSourceGuarantee(ctx, storagesql.ExtendSourceGuaranteeParams{
			ID: source, RetainedUntil: timestamp(result.RetainedUntil), IssuedAt: timestamp(issuedAt),
		}); err != nil {
			return err
		}
		if err := q.FinishRefresh(ctx, storagesql.FinishRefreshParams{ID: c.id, Failed: result.DefinitiveFailure}); err != nil {
			return err
		}
		if err := duePiece(ctx, tx, cid); err != nil {
			return err
		}
		return finishIO(ctx, tx, c, -1)
	})
}
